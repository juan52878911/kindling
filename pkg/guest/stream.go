package guest

// Ejecución en streaming: la que usan los sandboxes.
//
// /exec (exec.go) devuelve la salida entera al final y mezclada, que es lo que
// necesita poblar un volumen. Un agente de código necesita otra cosa: ver la
// salida según sale, stdout y stderr por separado, con un plazo, con stdin, y sin
// que un comando que escupe gigas tumbe a nadie. Eso es /exec/stream.
//
// Mismas reglas que /exec: solo existe si el kernel arrancó con kling.exec=1, y
// un código de salida distinto de cero no es un error HTTP.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// chunkSize es el mayor trozo de salida por evento. Pequeño para que la salida
// llegue pronto; no tanto como para que el sobre JSON pese más que el dato.
const chunkSize = 32 << 10

// StreamExecHandler sirve POST /exec/stream: recibe un api.ExecRequest y
// responde un flujo NDJSON de api.ExecEvent. env es el entorno base de los
// comandos (el del agente, con NODE_PATH/PYTHONPATH de los volúmenes).
func StreamExecHandler(env []string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { handleStreamExec(env, w, r) }
}

func handleStreamExec(env []string, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	if !takeExec(w) {
		return
	}
	soltar := unaVez(execLim.give)
	defer soltar()
	var req api.ExecRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*api.ExecMaxStdin+64<<10)).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid body: %v", err), http.StatusBadRequest)
		return
	}
	timeout, maxOut, err := req.Limits()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	out := newEmitter(w)

	ctx, quitar := contextoExec(r.Context(), soltar)
	defer quitar()
	res := runStreaming(ctx, env, req, timeout, maxOut, out)
	out.emit(res)
}

// runStreaming ejecuta el comando mandando su salida a out, y devuelve el evento
// final (Exit o Error).
func runStreaming(ctx context.Context, env []string, req api.ExecRequest, timeout time.Duration, maxOut int, out *emitter) api.ExecEvent {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Con sesión, el comando corre dentro de una shell que vuelca su cwd y su
	// entorno finales por el descriptor 3 (sesiones.go).
	argv, dir, baseEnv := req.Cmd, req.Dir, env
	var cp *capturaSesion
	var errSesion string
	if req.Session != "" {
		ses, ok := usarSesion(req.Session)
		if !ok {
			return api.ExecEvent{Error: fmt.Sprintf("no session %q (expired or never created)", req.Session)}
		}
		baseEnv = ses.entornoDe(env)
		if dir == "" {
			dir = ses.dir
		}
		yo, _ := os.Executable()
		argv = []string{"sh", "-c", envolturaSesion, "sh", guionDe(req.Cmd), yo}
		var err error
		if cp, err = nuevaCaptura(); err != nil {
			return api.ExecEvent{Error: fmt.Sprintf("session capture: %v", err)}
		}
	}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), baseEnv...), req.Env...)
	previa.lanza(req.Cmd, cmd.Env, dir)
	if cp != nil {
		cmd.ExtraFiles = []*os.File{cp.pw}
	}
	if req.User != "" {
		cred, home, err := credencialExec(req.User)
		if err != nil {
			return api.ExecEvent{Error: fmt.Sprintf("user %q: %v", req.User, err)}
		}
		if cred != nil {
			cmd.SysProcAttr = &syscall.SysProcAttr{Credential: cred}
			if home != "" {
				// La HOME del usuario, salvo que la pida el propio exec.
				cmd.Env = append(setEnv(append([]string(nil), baseEnv...), "HOME", home), req.Env...)
			}
		}
	}
	if len(req.Stdin) > 0 {
		cmd.Stdin = bytes.NewReader(req.Stdin)
	}
	// Al vencer el plazo o cortarse la petición se mata el GRUPO entero: un
	// `sh -c` que lanzó hijos los dejaría vivos, escribiendo en la tubería, y
	// Wait no volvería nunca.
	cmd.Cancel = func() error {
		KillGroup(cmd)
		return nil
	}
	// Y si aun así un nieto que escapó del grupo sostiene la tubería abierta, no
	// se le espera más de esto.
	//
	// 30 s y no 2: bajo carga (medido con 60 ejecuciones a la vez sobre 6 vCPU)
	// el proceso terminaba y el vaciado de sus tuberías no llegaba a tiempo, así
	// que Wait devolvía "WaitDelay expired" y un comando que había ido bien se
	// reportaba como error. Este plazo es una red de seguridad contra nietos
	// escapados, no un límite de rendimiento: acortarlo no protege de nada y
	// convierte la lentitud del host en un fallo.
	cmd.WaitDelay = 30 * time.Second

	stdout := &streamWriter{out: out, stream: "stdout", left: maxOut}
	stderr := &streamWriter{out: out, stream: "stderr", left: maxOut}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	start := time.Now()
	exitCh, err := DefaultReaper.StartTracked(cmd)
	if err != nil {
		if cp != nil {
			cp.abortar()
		}
		return api.ExecEvent{Error: fmt.Sprintf("could not execute %q: %v", req.Cmd[0], err)}
	}
	if cp != nil {
		cp.arrancada()
	}
	err = WaitFor(cmd, exitCh)
	if cmd.Process != nil {
		DefaultReaper.Forget(cmd.Process.Pid)
	}
	if cp != nil {
		// Solo si el trap llegó a escribir: un comando matado por el plazo no
		// toca la sesión.
		if st, ok := cp.resultado(); ok {
			if err := guardarEstado(req.Session, st.dir, envComoMapa(append(append([]string(nil), baseEnv...), req.Env...)), st.env); err != nil {
				errSesion = err.Error()
			}
		} else if cp.excedido.Load() {
			errSesion = fmt.Sprintf("session state not saved: the environment after the command exceeds %d bytes", api.SessionMaxEnv)
		}
	}
	ev := api.ExecEvent{
		DurationMS: time.Since(start).Milliseconds(),
		Truncated:  stdout.truncated || stderr.truncated,
		TimedOut:   ctx.Err() == context.DeadlineExceeded,
	}
	code := 0
	if err != nil {
		c, ok := ExitCodeOf(err)
		// El proceso pudo terminar perfectamente y fallar el ESPERARLO (el caso
		// real: WaitDelay agotado mientras se vaciaban sus tuberías en un host
		// cargado). Si hay estado de salida, ese es el resultado: decir "no pude
		// ejecutarlo" de algo que se ejecutó y terminó es mentir.
		if !ok && cmd.ProcessState != nil {
			c, ok = cmd.ProcessState.ExitCode(), true
		}
		if !ok {
			if ev.TimedOut {
				// Matado por el plazo: el código de un SIGKILL, que es lo que
				// devolvería una shell.
				c = 137
			} else {
				return api.ExecEvent{Error: fmt.Sprintf("running %q: %v", req.Cmd[0], err)}
			}
		}
		code = c
	}
	ev.Exit = &code
	ev.Error = errSesion
	return ev
}

// emitter escribe eventos NDJSON y los empuja al momento. Lo usan a la vez los
// dos flujos, de ahí el cerrojo.
type emitter struct {
	mu   sync.Mutex
	w    io.Writer
	fl   http.Flusher
	enc  *json.Encoder
	rc   *http.ResponseController
	roto bool // una escritura falló: el cliente se fue o está colgado

	// Salida que espera a juntarse con la siguiente (ver salida).
	espera []byte
	flujo  string
	ultimo time.Time // cuándo acabó el último envío
	aviso  *time.Timer
}

// pausaEntreEnvios es lo más que un trozo pequeño espera a que llegue otro.
// Variable para los tests.
var pausaEntreEnvios = time.Millisecond

// topeEscrituraEvento es lo que puede tardar un evento en escribirse y
// vaciarse: un cliente colgado no puede retener el cerrojo (y con él los dos
// flujos del comando) indefinidamente. Variable para los tests.
var topeEscrituraEvento = 30 * time.Second

func newEmitter(w http.ResponseWriter) *emitter {
	fl, _ := w.(http.Flusher)
	return &emitter{w: w, fl: fl, enc: json.NewEncoder(w), rc: http.NewResponseController(w)}
}

// salida manda b, de stdout o stderr. Un programa que escribe de 1 KiB en 1 KiB
// daba un evento, un envío y dos cambios de proceso por cada uno: 8 MiB eran
// miles. Lo que llega a menos de pausaEntreEnvios del envío anterior espera a
// juntarse, como mucho ese tiempo; lo demás sale en el acto. Entre los dos
// flujos se conserva el orden en que llegaron.
func (e *emitter) salida(flujo string, b []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.flujo != flujo {
		e.soltar()
		e.flujo = flujo
	}
	e.espera = append(e.espera, b...)
	falta := pausaEntreEnvios - time.Since(e.ultimo)
	if len(e.espera) >= chunkSize || falta <= 0 {
		e.soltar()
		return
	}
	if e.aviso == nil {
		e.aviso = time.AfterFunc(falta, func() {
			e.mu.Lock()
			defer e.mu.Unlock()
			e.aviso = nil
			e.soltar()
		})
	}
}

// soltar manda lo que esperaba. Con el cerrojo cogido.
func (e *emitter) soltar() {
	for b := e.espera; len(b) > 0; {
		n := min(len(b), chunkSize)
		e.mandar(api.ExecEvent{Stream: e.flujo, Data: b[:n]})
		b = b[n:]
	}
	e.espera = e.espera[:0]
}

// emit manda ev detrás de toda la salida anterior.
func (e *emitter) emit(ev api.ExecEvent) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.soltar()
	e.mandar(ev)
}

func (e *emitter) mandar(ev api.ExecEvent) {
	// Un error de escritura es que quien llama se fue: el comando se corta por
	// el contexto de la petición, aquí no hay nada más que hacer.
	if e.roto {
		return
	}
	if e.rc != nil {
		// Sin soporte (un grabador de tests) el error se ignora.
		_ = e.rc.SetWriteDeadline(time.Now().Add(topeEscrituraEvento))
	}
	if err := e.enc.Encode(ev); err != nil {
		e.roto = true
		return
	}
	if e.fl != nil {
		e.fl.Flush()
	}
	e.ultimo = time.Now()
}

// streamWriter trocea la salida de un flujo en eventos y deja de mandar al
// llegar al tope, sin dejar de leer: cortar la tubería mataría el proceso con
// SIGPIPE, y un comando que habla mucho no tiene por qué fallar por eso.
type streamWriter struct {
	out       *emitter
	stream    string
	left      int
	truncated bool
}

func (s *streamWriter) Write(p []byte) (int, error) {
	n := len(p)
	if s.left <= 0 {
		if n > 0 {
			s.truncated = true
		}
		return n, nil
	}
	if len(p) > s.left {
		p = p[:s.left]
		s.truncated = true
	}
	s.left -= len(p)
	s.out.salida(s.stream, p)
	return n, nil
}
