package daemon

// Exec, ficheros y sandboxes: lo que el daemon hace es comprobar que la máquina
// puede recibirlos, hablar con el agente del invitado —que solo es alcanzable
// desde aquí— y pasar la respuesta en streaming, sin fiarse de lo que el
// invitado mande: el código de dentro se considera hostil, y el agente corre
// dentro.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/juan52878911/kindling/internal/execflujo"
	"github.com/juan52878911/kindling/internal/machine"
	"github.com/juan52878911/kindling/pkg/api"
)

// execStatus traduce los errores del manager a códigos HTTP.
func execStatus(err error) int {
	switch {
	case errors.Is(err, machine.ErrNoMachine):
		return http.StatusNotFound
	case errors.Is(err, machine.ErrExecNotAllowed):
		return http.StatusForbidden
	case errors.Is(err, machine.ErrNotRunning), errors.Is(err, machine.ErrExecNotInSnapshot):
		return http.StatusConflict
	}
	return http.StatusBadGateway
}

func guestBase(mc *api.Machine) string {
	return "http://" + mc.Addr(api.GuestPort)
}

// agentWait es cuánto se espera a que el agente del invitado escuche. Una
// máquina recién arrancada en frío tarda unos segundos en tenerlo: `kling run`
// vuelve cuando el VMM arranca, no cuando el invitado está listo, y un exec justo
// detrás no debe fallar por eso. Si ya escucha, no cuesta nada.
const agentWait = 30 * time.Second

func (s *Server) waitAgent(ctx context.Context, mc *api.Machine) error {
	if err := s.esperarPuerto(ctx, mc, api.GuestPort, agentWait); err != nil {
		return fmt.Errorf("the guest agent of %s is not listening: %w", mc.Name, err)
	}
	return nil
}

// errDejoDeCorrer: la máquina se congeló (o se paró) mientras se esperaba a
// su agente. esperarPuerto lo devuelve en cuanto lo ve, en vez de seguir
// sondeando un reenvío muerto hasta el plazo.
var errDejoDeCorrer = errors.New("the machine stopped running while waiting for it")

// sigueCorriendo dice si id puede seguir llegando a escuchar: existe, no está
// congelada, pausada, parada ni fallida, y no va camino de estarlo. "created"
// cuenta como viva (aún arrancando).
func (s *Server) sigueCorriendo(id string) bool {
	mc, ok := s.mgr.Get(id)
	if !ok || mc.Transition != "" {
		return false
	}
	switch mc.State {
	case api.StateWarm, api.StatePaused, api.StateStopped, api.StateFailed:
		return false
	}
	return true
}

// objetivoConAgente es ExecTarget y waitAgent, lo que hacen exec, shell y
// ficheros antes de hablar con el invitado. Si la máquina se congela entre
// los dos —daemon.idle_freeze la congela justo cuando llega la petición, o
// un freeze desde otra terminal—, se vuelve a pedir el objetivo, que la
// descongela, y se espera otra vez: antes el exec esperaba 30 s a un agente
// que ya no estaba y acababa en 504. Una sola vez: si vuelve a pasar, alguien
// la está congelando a propósito y el error es suyo.
func (s *Server) objetivoConAgente(ctx context.Context, ref string) (*api.Machine, int, error) {
	for intento := 0; ; intento++ {
		mc, err := s.mgr.ExecTarget(ctx, ref)
		if err != nil {
			return nil, execStatus(err), err
		}
		err = s.esperarAgenteUnaVez(ctx, mc)
		if err == nil {
			return mc, 0, nil
		}
		if !errors.Is(err, errDejoDeCorrer) || intento > 0 {
			return nil, http.StatusGatewayTimeout, err
		}
	}
}

// maxAgentesVistos acota agentesVistos: con más entradas se vacía entera (las
// de máquinas borradas no se retiran una a una). Variable para los tests.
var maxAgentesVistos = 4096

// firmaAgente identifica la vida de VMM en la que se vio escuchar al agente
// de mc: su PID y cuándo se lanzó ese proceso (VMMStartedAt). Un freeze y
// thaw, un stop y start o un VMM nuevo cambian las dos cosas, y con ellas la
// firma. Pausar y reanudar no (G-08): es el mismo proceso con el mismo
// agente, aunque StartedAt se reescriba al reanudar. Un estado de antes de
// VMMStartedAt usa StartedAt, como siempre. "" = no se sabe decir (sin PID o
// sin arranque): entonces no se recuerda nada.
func firmaAgente(mc *api.Machine) string {
	desde := mc.VMMStartedAt
	if desde == nil {
		desde = mc.StartedAt
	}
	if mc.PID <= 0 || desde == nil {
		return ""
	}
	return strconv.Itoa(mc.PID) + "@" + strconv.FormatInt(desde.UnixNano(), 10)
}

// agenteVisto dice si el agente de mc ya contestó en esta misma vida de su
// VMM. P8: cada exec, shell o fichero sondeaba el puerto del agente antes de
// hablarle (un connect y close en Linux; en macOS un transporte HTTP y una
// conexión unix nuevos con el ayudante), aunque el anterior acabara de
// hablar con él. Un agente que muere sin que muera el VMM sigue siendo
// posible; entonces la petición falla al hablarle, en vez de esperar 30 s a
// que vuelva, y olvidarAgente hace que la siguiente vuelva a sondear.
func (s *Server) agenteVisto(mc *api.Machine) bool {
	f := firmaAgente(mc)
	if f == "" {
		return false
	}
	s.agentesMu.Lock()
	defer s.agentesMu.Unlock()
	return s.agentesVistos[mc.ID] == f
}

// marcarAgente recuerda que el agente de mc contestó.
func (s *Server) marcarAgente(mc *api.Machine) {
	f := firmaAgente(mc)
	if f == "" {
		return
	}
	s.agentesMu.Lock()
	defer s.agentesMu.Unlock()
	if s.agentesVistos == nil || len(s.agentesVistos) >= maxAgentesVistos {
		s.agentesVistos = map[string]string{}
	}
	s.agentesVistos[mc.ID] = f
}

// esperarAgenteUnaVez es waitAgent salvo que el agente de mc ya contestara
// en esta vida de su VMM (agenteVisto).
func (s *Server) esperarAgenteUnaVez(ctx context.Context, mc *api.Machine) error {
	if s.agenteVisto(mc) {
		return nil
	}
	sondear := s.sondearAgente
	if sondear == nil {
		sondear = s.waitAgent
	}
	if err := sondear(ctx, mc); err != nil {
		return err
	}
	s.marcarAgente(mc)
	return nil
}

// olvidarAgente hace que la próxima petición a id vuelva a sondear su agente.
func (s *Server) olvidarAgente(id string) {
	s.agentesMu.Lock()
	defer s.agentesMu.Unlock()
	delete(s.agentesVistos, id)
}

// execInterrumpido explica por qué se cortó un exec en curso cuando fue porque
// la máquina dejó de correr mientras tanto: un freeze (daemon.idle_freeze o
// desde otra terminal), un stop, un rm o el VMM muerto se llevan el reenvío
// con el invitado, y lo que llegaba era un EOF pelado ("talking to the guest
// agent: Post ...: EOF") o el corte genérico de readExecEvents, sin decir que
// el comando no falló por sí mismo. Devuelve nil si la máquina sigue
// corriendo: entonces el error original es el bueno.
//
// No se reintenta: el comando pudo llegar a arrancar (o a acabar) en el
// invitado, y repetirlo no es seguro. Quien llama decide.
func (s *Server) execInterrumpido(id string) error {
	mc, ok := s.mgr.Get(id)
	if !ok {
		return errors.New("the machine was removed while the command ran")
	}
	switch {
	case mc.Transition == api.TransitionFreezing || mc.State == api.StateWarm:
		return errors.New("the machine was frozen while the command ran; run it again (exec thaws it)")
	case mc.Transition == api.TransitionRemoving:
		return errors.New("the machine was removed while the command ran")
	case mc.Transition == api.TransitionStopping || mc.State == api.StateStopped:
		return errors.New("the machine was stopped while the command ran")
	case mc.State == api.StateFailed:
		return errors.New("the machine failed (its VMM died) while the command ran")
	}
	return nil
}

// explicarCorte cambia el evento de corte de readExecEvents (msgCorte) por
// execInterrumpido si la máquina id dejó de correr. Los demás eventos, y los
// cortes con la máquina aún viva, pasan tal cual.
func (s *Server) explicarCorte(id string, ev api.ExecEvent) api.ExecEvent {
	if !strings.HasPrefix(ev.Error, msgCorte) {
		return ev
	}
	if err := s.execInterrumpido(id); err != nil {
		ev.Error = err.Error()
	}
	return ev
}

// tooOldAgent es la respuesta cuando el agente del invitado no conoce la ruta:
// la imagen se construyó antes de v0.7.
func tooOldAgent(mc *api.Machine) error {
	return fmt.Errorf("the guest agent in image %q predates exec streaming and files (kindling v0.7); "+
		"rebuild the image (kling image build -builder base, or kling image toolchain)", mc.Image)
}

// handleExec sirve POST /machines/{ref}/exec: NDJSON de api.ExecEvent, o con
// ?wait=1 un api.ExecResult al terminar.
func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	soltar, ok := s.tomarSesionGuest(w, r)
	if !ok {
		return
	}
	defer soltar()
	var req api.ExecRequest
	// El stdin viaja en base64 (4/3 del tamaño) y con su sobre JSON.
	if err := decodeJSONCon(w, r, &req, 2*api.ExecMaxStdin+64<<10); err != nil {
		fail(w, jsonBodyStatus(err), fmt.Errorf("invalid body: %w", err))
		return
	}
	_, maxOut, err := req.Limits()
	if err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	mc, code, err := s.objetivoConAgente(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, code, err)
		return
	}
	// Los marcadores de sus credenciales, delante: lo que pida el exec manda.
	req.Env = append(s.mgr.EnvCredenciales(mc.ID), req.Env...)
	body, code, err := openGuestExec(r.Context(), guestBase(mc), req)
	if err != nil {
		if code == http.StatusNotImplemented {
			err = tooOldAgent(mc)
		} else if code == http.StatusBadGateway {
			s.olvidarAgente(mc.ID)
			// La conexión se cayó antes de las cabeceras: si es que la
			// máquina se congeló o paró entretanto, se dice eso (409).
			if e := s.execInterrumpido(mc.ID); e != nil {
				code, err = http.StatusConflict, e
			}
		}
		fail(w, code, err)
		return
	}
	defer body.Close()

	wait := r.URL.Query().Get("wait") == "1"
	events := readExecEvents(body, topeSalidaExec(maxOut, wait))
	if wait {
		res, err := aggregateExec(events)
		if err != nil {
			code := http.StatusBadGateway
			if strings.HasPrefix(err.Error(), msgCorte) {
				if e := s.execInterrumpido(mc.ID); e != nil {
					code, err = http.StatusConflict, e
				}
			}
			fail(w, code, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	enc := json.NewEncoder(w)
	var linea []byte
	for ev := range events {
		var err error
		if ev.Stream != "" {
			linea = execflujo.Escribir(linea[:0], ev.Stream, ev.Data)
			_, err = w.Write(linea)
		} else {
			if ev.Error != "" {
				ev = s.explicarCorte(mc.ID, ev)
			}
			err = enc.Encode(ev)
		}
		if err != nil {
			// Quien llamaba se fue. Al volver, el contexto de la petición se
			// cancela, se corta la conexión con el invitado y el agente mata el
			// comando.
			return
		}
		if fl != nil {
			fl.Flush()
		}
	}
}

// execBodyGrace es el margen, sobre el timeout del comando, que se espera al
// flujo de /exec/stream antes de darlo por muerto: cubre matar el proceso y
// mandar el evento final. Variable y no const solo para que los tests puedan
// acortarla.
var execBodyGrace = 30 * time.Second

// execBodyTimeout es el plazo de inactividad para el cuerpo de /exec/stream de
// req: su timeout (el mismo que aplica el agente) más execBodyGrace. Si req no
// es válido —handleExec ya lo rechaza antes— se usa el tope, ExecMaxTimeout.
func execBodyTimeout(req api.ExecRequest) time.Duration {
	timeout, _, err := req.Limits()
	if err != nil || timeout <= 0 {
		timeout = api.ExecMaxTimeout
	}
	return timeout + execBodyGrace
}

// openGuestExec pide al agente del invitado en base que ejecute req y devuelve
// su flujo NDJSON. Si falla, code es el estado HTTP con el que contestar (501:
// el agente no conoce la ruta; 429: tiene llenas sus plazas de exec).
func openGuestExec(ctx context.Context, base string, req api.ExecRequest) (io.ReadCloser, int, error) {
	body, _ := json.Marshal(req)
	// El agente no manda las cabeceras hasta la primera salida del comando: uno
	// callado las retrasa hasta acabar. Se esperan lo mismo que el cuerpo, su
	// timeout más execBodyGrace, no los plazoCabeceras (5 min) de siempre.
	ctx = conPlazoCabeceras(ctx, execBodyTimeout(req))
	// B-16: además del plazo de inactividad del cuerpo, uno TOTAL con el mismo
	// valor desde que se pide. Un agente que gotee líneas vacías o eventos de
	// un flujo desconocido no deja nunca de dar señales de vida, y retendría la
	// goroutine, la conexión y la plaza del inquilino mientras quien llama siga
	// conectado. El agente mata el comando en su timeout y manda el evento
	// final; execBodyGrace cubre eso.
	ctx, cancel := context.WithTimeout(ctx, execBodyTimeout(req))
	greq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/exec/stream", bytes.NewReader(body))
	if err != nil {
		cancel()
		return nil, http.StatusInternalServerError, err
	}
	greq.Header.Set("Content-Type", "application/json")
	resp, err := guestClient.Do(greq)
	if err != nil {
		cancel()
		return nil, http.StatusBadGateway, fmt.Errorf("talking to the guest agent: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		// D-01: si el invitado deja de mandar NADA, se corta en vez de dejar
		// el escáner de readExecEvents esperando para siempre. Pero el plazo
		// NO es guestProgressTimeout: un comando silencioso (`sleep 120`, una
		// compilación, `npm ci`) puede callar legítimamente hasta su propio
		// timeout, y el agente ya lo mata al llegar ahí y manda el evento
		// final. Se le da ese timeout más execBodyGrace de margen.
		return cuerpoConPlazo{wrapGuestBodyCon(resp.Body, execBodyTimeout(req)), cancel}, 0, nil
	}
	defer cancel()
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, http.StatusNotImplemented, errors.New("the guest agent has no exec streaming")
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	switch resp.StatusCode {
	case http.StatusBadRequest:
		return nil, http.StatusBadRequest, fmt.Errorf("guest agent: %s", strings.TrimSpace(string(msg)))
	case http.StatusTooManyRequests:
		return nil, http.StatusTooManyRequests, invitadoOcupado(msg)
	}
	return nil, http.StatusBadGateway, fmt.Errorf("guest agent: %s", strings.TrimSpace(string(msg)))
}

// cuerpoConPlazo suelta el plazo total del flujo de exec al cerrarlo.
type cuerpoConPlazo struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c cuerpoConPlazo) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// errInvitadoOcupado: el agente del invitado contestó 429 porque ya corre
// todos los exec (64) o todas las shells (8) que admite. Se contesta 429 con
// code guest_busy y Retry-After, no 502: quien llama tiene que poder
// distinguir "espera y reintenta" de "el agente no contesta".
var errInvitadoOcupado = errors.New("the guest agent is busy")

// guestBusyRetryAfter son los segundos del Retry-After de un guest_busy. Es
// una pista, no una promesa: una plaza se libra cuando acaba un comando.
const guestBusyRetryAfter = "1"

// ocupado es el error de un 429 del agente: su texto es el del agente (dice
// el tope) y errors.Is lo reconoce como errInvitadoOcupado.
type ocupado struct{ msg string }

func (e *ocupado) Error() string        { return e.msg }
func (e *ocupado) Is(target error) bool { return target == errInvitadoOcupado }

func invitadoOcupado(msg []byte) error {
	return &ocupado{msg: "guest agent: " + strings.TrimSpace(string(msg))}
}

// msgCorte es el principio del evento de error que readExecEvents manda cuando
// el flujo se acaba sin evento final; handleExec lo reconoce para explicarlo
// (explicarCorte).
const msgCorte = "the guest stopped answering before the command finished"

// readExecEvents lee el flujo del invitado y lo pasa como eventos ya validados.
// Garantiza lo que el invitado podría no cumplir: que ningún flujo pase de
// maxOut, que los flujos se llamen stdout o stderr, y que haya exactamente un
// evento final (Exit o Error), que es siempre el último. Los Data de un evento
// solo valen hasta el siguiente.
func readExecEvents(body io.Reader, maxOut int) iter.Seq[api.ExecEvent] {
	return func(yield func(api.ExecEvent) bool) {
		left := map[string]int{"stdout": maxOut, "stderr": maxOut}
		truncated := false
		buf := bufsExec.Get().(*[64 << 10]byte)
		defer bufsExec.Put(buf)
		sc := bufio.NewScanner(body)
		sc.Buffer(buf[:], 1<<20)
		var datos []byte
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var ev api.ExecEvent
			var ok bool
			if ev.Stream, ev.Data, ok = execflujo.Leer(datos[:0], line); ok {
				datos = ev.Data
			} else if err := json.Unmarshal(line, &ev); err != nil {
				yield(api.ExecEvent{Error: fmt.Sprintf("the guest agent sent an unreadable event: %v", err)})
				return
			}
			switch {
			case ev.Error != "":
				yield(api.ExecEvent{Error: ev.Error})
				return
			case ev.Exit != nil:
				yield(api.ExecEvent{Exit: ev.Exit, DurationMS: ev.DurationMS,
					Truncated: ev.Truncated || truncated, TimedOut: ev.TimedOut})
				return
			case ev.Stream == "stdout" || ev.Stream == "stderr":
				n := left[ev.Stream]
				if len(ev.Data) > n {
					ev.Data = ev.Data[:n]
					truncated = true
				}
				left[ev.Stream] = n - len(ev.Data)
				if len(ev.Data) > 0 && !yield(api.ExecEvent{Stream: ev.Stream, Data: ev.Data}) {
					return
				}
			}
		}
		msg := msgCorte
		if err := sc.Err(); err != nil {
			msg += ": " + err.Error()
		}
		yield(api.ExecEvent{Error: msg})
	}
}

// bufsExec son los búferes de línea de readExecEvents: con uno nuevo por
// comando eran la mitad de la memoria de un exec corto.
var bufsExec = sync.Pool{New: func() any { return new([64 << 10]byte) }}

// topeSalidaExec es el tope por flujo de un exec: el pedido, salvo con ?wait=1,
// que lo junta todo en memoria y no pasa de api.ExecWaitMaxOutput.
func topeSalidaExec(maxOut int, wait bool) int {
	if wait && maxOut > api.ExecWaitMaxOutput {
		return api.ExecWaitMaxOutput
	}
	return maxOut
}

// aggregateExec junta el flujo en un resultado (?wait=1).
func aggregateExec(events iter.Seq[api.ExecEvent]) (*api.ExecResult, error) {
	var stdout, stderr bytes.Buffer
	for ev := range events {
		switch {
		case ev.Error != "":
			return nil, errors.New(ev.Error)
		case ev.Exit != nil:
			return &api.ExecResult{ExitCode: *ev.Exit, Stdout: stdout.Bytes(), Stderr: stderr.Bytes(),
				DurationMS: ev.DurationMS, Truncated: ev.Truncated, TimedOut: ev.TimedOut}, nil
		case ev.Stream == "stderr":
			stderr.Write(ev.Data)
		default:
			stdout.Write(ev.Data)
		}
	}
	return nil, errors.New("the exec stream ended without an exit code")
}

// handleFiles sirve GET/PUT/DELETE /machines/{ref}/files?path=...
func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	soltar, ok := s.tomarSesionGuest(w, r)
	if !ok {
		return
	}
	defer soltar()
	q := url.Values{}
	for _, k := range []string{"path", "stat", "mode", "mkdir", "list", "format"} {
		if v := r.URL.Query().Get(k); v != "" {
			q.Set(k, v)
		}
	}
	if q.Get("path") == "" {
		fail(w, http.StatusBadRequest, errors.New("missing path"))
		return
	}
	var body io.Reader
	if r.Method == http.MethodPut {
		if r.ContentLength > api.FileMaxUpload {
			fail(w, http.StatusRequestEntityTooLarge, fmt.Errorf("upload is %d bytes; the limit is %d", r.ContentLength, api.FileMaxUpload))
			return
		}
		// El plazo de lectura del servidor (30 s) es para peticiones JSON; subir
		// 64 MiB por un túnel SSH lento puede tardar más.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(15 * time.Minute))
		body = io.LimitReader(r.Body, api.FileMaxUpload+1)
	}

	mc, code, err := s.objetivoConAgente(r.Context(), r.PathValue("ref"))
	if err != nil {
		fail(w, code, err)
		return
	}
	greq, err := http.NewRequestWithContext(r.Context(), r.Method, guestBase(mc)+"/files?"+q.Encode(), body)
	if err != nil {
		fail(w, http.StatusInternalServerError, err)
		return
	}
	if r.ContentLength > 0 {
		greq.ContentLength = r.ContentLength
	}
	resp, err := guestClient.Do(greq)
	if err != nil {
		s.olvidarAgente(mc.ID)
		fail(w, http.StatusBadGateway, fmt.Errorf("talking to the guest agent: %w", err))
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		text := strings.TrimSpace(string(msg))
		// Un 404 sin cuerpo propio del agente es que no conoce la ruta.
		if resp.StatusCode == http.StatusNotFound && strings.HasPrefix(text, "404 page not found") {
			fail(w, http.StatusNotImplemented, tooOldAgent(mc))
			return
		}
		code := resp.StatusCode
		if code >= 500 {
			code = http.StatusBadGateway
		}
		fail(w, code, errors.New(text))
		return
	}
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		w.Header().Set("Content-Length", cl)
	}
	w.WriteHeader(resp.StatusCode)
	// Tope también aquí: el invitado dice lo que quiera en Content-Length.
	// wrapGuestBody (D-01) acota el progreso de la descarga.
	_, _ = io.Copy(w, io.LimitReader(wrapGuestBody(resp.Body), api.FileMaxDownload))
}

// handleCreateSandbox sirve POST /sandboxes.
func (s *Server) handleCreateSandbox(w http.ResponseWriter, r *http.Request) {
	var req api.SandboxRequest
	if err := decodeJSON(w, r, &req); err != nil {
		fail(w, jsonBodyStatus(err), err)
		return
	}
	// kling.graph y kling.graph.* las pone solo el daemon (grafos).
	if err := api.ValidateNoGraphLabels(req.Labels); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	if err := validarTopesRun(req.Labels, req.AllowDomains); err != nil {
		fail(w, http.StatusBadRequest, err)
		return
	}
	ttl := req.TTLSeconds
	if ttl == 0 {
		ttl = api.SandboxDefaultTTL
	}
	if ttl < 0 || ttl > api.SandboxMaxTTL {
		fail(w, http.StatusBadRequest, fmt.Errorf("ttl_seconds must be between 1 and %d", api.SandboxMaxTTL))
		return
	}
	if req.Image != "" && req.From != "" {
		fail(w, http.StatusBadRequest, errors.New("pass image or from, not both"))
		return
	}
	if req.Image == "" && req.From == "" {
		fail(w, http.StatusBadRequest, errors.New("missing image (or from, a snapshot made with allow_exec). "+
			"Any image with the guest agent works: kling image toolchain builds one with node and python"))
		return
	}
	onTTL := req.OnTTL
	switch onTTL {
	case "", api.OnTTLRemove:
		onTTL = api.OnTTLRemove
	case api.OnTTLFreeze:
	default:
		fail(w, http.StatusBadRequest, fmt.Errorf("invalid on_ttl %q: use %q or %q", req.OnTTL, api.OnTTLRemove, api.OnTTLFreeze))
		return
	}
	egress := req.Egress
	if egress == "" {
		// Sin red por defecto: lo que corre en un sandbox lo escribió un agente, y
		// no se le da salida a nada que no se haya pedido.
		egress = "none"
	}
	if req.Image != "" {
		has, err := s.mgr.ImageHasAgent(r.Context(), req.Image)
		switch {
		case errors.Is(err, machine.ErrNoDebugfs):
			// Sin debugfs (un Mac sin e2fsprogs de Homebrew) no se puede mirar
			// dentro de la imagen. Es una comprobación de diagnóstico: se sigue,
			// y si no hay agente la espera de más abajo lo dirá.
			log.Printf("warning: could not check whether %q has a guest agent: %v", req.Image, err)
			has, err = true, nil
		}
		if err != nil {
			fail(w, http.StatusBadRequest, fmt.Errorf("image %q: %w", req.Image, err))
			return
		}
		if !has {
			fail(w, http.StatusBadRequest, fmt.Errorf("image %q has no guest agent, so nobody inside would run commands; "+
				"build one with kling image build -builder base (or kling image toolchain)", req.Image))
			return
		}
	}

	labels := map[string]string{}
	for k, v := range req.Labels {
		labels[k] = v
	}
	labels[api.LabelKind] = api.KindSandbox

	mc, err := s.mgr.Run(r.Context(), api.RunRequest{
		Name: req.Name, Image: req.Image, From: req.From,
		VCPUs: req.VCPUs, MemMiB: req.MemMiB, CPUPct: req.CPUPct,
		Egress: egress, AllowDomains: req.AllowDomains,
		TTLSeconds: ttl, OnTTL: onTTL,
		Volumes: req.Volumes, Shares: req.Shares, Labels: labels,
		AllowExec: true,
		WaitReady: req.WaitReady, ReadyTimeoutSeconds: req.ReadyTimeoutSeconds,
	})
	if err != nil {
		fail(w, runStatus(err), err)
		return
	}
	// Se devuelve cuando el agente ya escucha: quien crea un sandbox va a
	// ejecutar algo acto seguido, y un "connection refused" en la primera
	// llamada sería culpa nuestra.
	// 2 minutos y no 1: con el host cargado —decenas de microVMs arrancando a la
	// vez— el invitado tarda más en llegar a escuchar, y rendirse antes destruye
	// una máquina que iba a funcionar. Medido con 36 sandboxes de 1,5 GiB
	// arrancando en ráfaga.
	if err := s.esperarPuerto(r.Context(), mc, api.GuestPort, 2*time.Minute); err != nil {
		fail(w, http.StatusGatewayTimeout, s.abandonarSandbox(mc, err))
		return
	}
	writeJSON(w, http.StatusCreated, mc)
}

// sandbox resuelve ref a una máquina que sea un sandbox; las demás no se tocan
// por estas rutas.
func (s *Server) sandbox(w http.ResponseWriter, ref string) (*api.Machine, bool) {
	mc, ok := s.mgr.Get(ref)
	if !ok || mc.Labels[api.LabelKind] != api.KindSandbox {
		fail(w, http.StatusNotFound, fmt.Errorf("no sandbox %q", ref))
		return nil, false
	}
	return mc, true
}

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	out := []*api.Machine{}
	for _, mc := range filtrarMaquinas(r, s.mgr.List()) {
		if mc.Labels[api.LabelKind] == api.KindSandbox {
			out = append(out, mc)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleGetSandbox(w http.ResponseWriter, r *http.Request) {
	if mc, ok := s.sandbox(w, r.PathValue("ref")); ok {
		writeJSON(w, http.StatusOK, mc)
	}
}

func (s *Server) handleRenewSandbox(w http.ResponseWriter, r *http.Request) {
	mc, ok := s.sandbox(w, r.PathValue("ref"))
	if !ok {
		return
	}
	var req api.RenewRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			fail(w, jsonBodyStatus(err), err)
			return
		}
	}
	ttl := req.TTLSeconds
	if ttl == 0 {
		ttl = api.SandboxDefaultTTL
	}
	if ttl < 0 || ttl > api.SandboxMaxTTL {
		fail(w, http.StatusBadRequest, fmt.Errorf("ttl_seconds must be between 1 and %d", api.SandboxMaxTTL))
		return
	}
	out, err := s.mgr.Renew(mc.ID, ttl)
	if err != nil {
		fail(w, renewStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRenew reinicia el reloj del TTL de cualquier máquina que no sea un
// sandbox. Es lo que usa el planificador del gateway: despertar no renueva el
// TTL (un sandbox no debe alargar su vida por despertarse), así que quien
// gestiona la máquina lo renueva de forma explícita al despertarla y mientras
// la use. ttl_seconds 0 (o sin cuerpo) conserva el plazo que ya tenía.
//
// Un sandbox tiene su propia ruta, con su tope: por aquí se saltaría
// SandboxMaxTTL.
func (s *Server) handleRenew(w http.ResponseWriter, r *http.Request) {
	mc, ok := s.mgr.Get(r.PathValue("ref"))
	if !ok {
		fail(w, http.StatusNotFound, fmt.Errorf("no machine %q", r.PathValue("ref")))
		return
	}
	if mc.Labels[api.LabelKind] == api.KindSandbox {
		fail(w, http.StatusConflict, fmt.Errorf("%s is a sandbox; renew it with POST /sandboxes/%s/renew", mc.Name, mc.Name))
		return
	}
	var req api.RenewRequest
	if r.ContentLength != 0 {
		if err := decodeJSON(w, r, &req); err != nil {
			fail(w, jsonBodyStatus(err), err)
			return
		}
	}
	if req.TTLSeconds < 0 {
		fail(w, http.StatusBadRequest, fmt.Errorf("ttl_seconds can't be negative"))
		return
	}
	out, err := s.mgr.Renew(mc.ID, req.TTLSeconds)
	if err != nil {
		fail(w, renewStatus(err), err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleRemoveSandbox(w http.ResponseWriter, r *http.Request) {
	mc, ok := s.sandbox(w, r.PathValue("ref"))
	if !ok {
		return
	}
	if err := s.mgr.Remove(mc.ID); err != nil {
		// Como DELETE /machines/{ref}: 404 si ya no está (otro la borró entre
		// medias), 409 su estado, 500 el host. Antes, 500 todo.
		fail(w, cicloStatus(err), err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// renewStatus es el código de un error de renovar el TTL: 404 si no existe,
// 409 si no está en marcha, 500 lo del host. Antes salía por execStatus, que
// da 502 a lo que no conoce: aquí no hay invitado de por medio.
func renewStatus(err error) int {
	if errors.Is(err, machine.ErrNotRunning) {
		return http.StatusConflict
	}
	return cicloStatus(err)
}

// validarTopesRun aplica los topes de entrada de run y sandbox: etiquetas y
// allow_domains (api.ValidateLabels, api.ValidateAllowDomains).
func validarTopesRun(labels map[string]string, domains []string) error {
	if err := api.ValidateLabels(labels); err != nil {
		return err
	}
	return api.ValidateAllowDomains(domains)
}

// abandonarSandbox borra un sandbox cuyo agente no llegó a contestar y
// devuelve el error para el cliente. Si no se puede borrar, se dice en el log
// y en el error, con el ID: si no, queda una máquina que nadie sabe que existe.
func (s *Server) abandonarSandbox(mc *api.Machine, causa error) error {
	msg := fmt.Errorf("the sandbox booted but its guest agent never answered in 2m: %w.\n"+
		"The host is probably saturated: check `kling top` and `kling ps`, and give it fewer or smaller sandboxes", causa)
	if err := s.mgr.Remove(mc.ID); err != nil {
		log.Printf("sandbox %s (%s): couldn't remove it after its agent never answered: %v", mc.Name, mc.ID, err)
		return fmt.Errorf("%w\nIt could not be removed either (%v): remove it with kling rm %s", msg, err, mc.ID)
	}
	return msg
}
