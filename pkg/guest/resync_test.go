package guest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// falsos sustituye las llamadas al sistema por grabadoras, y las repone al
// acabar: el manejador se prueba sin root y en cualquier sistema.
func falsos(t *testing.T, errReloj, errEntropia error) (*time.Time, *[]byte) {
	t.Helper()
	var reloj time.Time
	var ent []byte
	viejoReloj, viejaEnt, viejoFichero, viejaGen := setClock, mixEntropy, generationFile, generation
	setClock = func(tm time.Time) error { reloj = tm; return errReloj }
	mixEntropy = func(b []byte) error { ent = append([]byte(nil), b...); return errEntropia }
	generationFile = filepath.Join(t.TempDir(), "run/kindling/generation")
	t.Cleanup(func() {
		// Lo que /resync hace tras contestar toca estas variables: que acabe
		// antes de reponerlas.
		func() { resyncMu.Lock(); defer resyncMu.Unlock() }()
		segundosVivos.Wait()
		setClock, mixEntropy, generationFile, generation = viejoReloj, viejaEnt, viejoFichero, viejaGen
	})
	return &reloj, &ent
}

func postResync(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	ResyncHandler()(rr, httptest.NewRequest(http.MethodPost, api.GuestResyncPath, strings.NewReader(body)))
	return rr
}

func cuerpo(t *testing.T, nano int64, ent []byte) string {
	b, err := json.Marshal(api.GuestResync{UnixNano: nano, Entropy: ent})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestResyncPoneRelojYEntropia(t *testing.T) {
	reloj, ent := falsos(t, nil, nil)
	host := time.Now().Add(7 * time.Minute)
	semilla := bytes.Repeat([]byte{0xAB}, api.GuestResyncEntropy)

	rr := postResync(t, cuerpo(t, host.UnixNano(), semilla))
	if rr.Code != http.StatusOK {
		t.Fatalf("código %d: %s", rr.Code, rr.Body)
	}
	if !reloj.Equal(host) {
		t.Fatalf("reloj = %v, quería %v", reloj, host)
	}
	if !bytes.Equal(*ent, semilla) {
		t.Fatalf("entropía = %x", *ent)
	}
	var res api.GuestResyncResult
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	// El invitado "iba" 7 minutos atrasado: es el caso de un thaw.
	if res.SkewMS < 6*60*1000 || res.SkewMS > 8*60*1000 {
		t.Fatalf("skew_ms = %d, quería ~420000", res.SkewMS)
	}
}

func TestResyncRechazaLoQueNoCuadra(t *testing.T) {
	reloj, ent := falsos(t, nil, nil)
	ahora := time.Now().UnixNano()
	casos := map[string]struct {
		body string
		code int
	}{
		"no es JSON":         {"{", 400},
		"entropía corta":     {cuerpo(t, ahora, make([]byte, 31)), 400},
		"entropía larga":     {cuerpo(t, ahora, make([]byte, 513)), 400},
		"sin entropía":       {`{"unix_nano":1}`, 400},
		"hora cero":          {cuerpo(t, 0, make([]byte, 64)), 400},
		"hora de 1999":       {cuerpo(t, time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano(), make([]byte, 64)), 400},
		"cuerpo desmesurado": {`{"entropy":"` + strings.Repeat("A", 5000) + `"}`, 413},
	}
	for nombre, c := range casos {
		if rr := postResync(t, c.body); rr.Code != c.code {
			t.Errorf("%s: código %d, quería %d (%s)", nombre, rr.Code, c.code, rr.Body)
		}
	}
	if !reloj.IsZero() || *ent != nil {
		t.Fatalf("una petición inválida llegó a tocar el sistema: reloj=%v ent=%x", reloj, *ent)
	}

	rr := httptest.NewRecorder()
	ResyncHandler()(rr, httptest.NewRequest(http.MethodPut, api.GuestResyncPath, nil))
	if rr.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT: %d", rr.Code)
	}
}

// Si no se puede resembrar, el reloj ni se toca y el daemon ve un 500: la
// entropía es lo que importa y no se debe tapar su fallo.
func TestResyncFalloDeEntropia(t *testing.T) {
	reloj, _ := falsos(t, nil, errors.New("sin CAP_SYS_ADMIN"))
	rr := postResync(t, cuerpo(t, time.Now().UnixNano(), make([]byte, 64)))
	if rr.Code != http.StatusInternalServerError || !strings.Contains(rr.Body.String(), "RNG") {
		t.Fatalf("código %d: %s", rr.Code, rr.Body)
	}
	if !reloj.IsZero() {
		t.Fatal("se puso el reloj sin haber resembrado")
	}
}

func TestResyncRegistradaEnElAgente(t *testing.T) {
	falsos(t, nil, nil)
	a := &Agent{Reaper: DefaultReaper, Volumes: &Volumes{}}
	mux := http.NewServeMux()
	a.Register(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, api.GuestResyncPath,
		strings.NewReader(cuerpo(t, time.Now().UnixNano(), make([]byte, 64)))))
	if rr.Code != http.StatusOK {
		t.Fatalf("POST /resync por el mux del agente: %d %s", rr.Code, rr.Body)
	}
}

func TestIsControlPath(t *testing.T) {
	for _, p := range []string{"/resync", "/resync/x", "/volume/release", "/volume", "/exec", "/exec/pty", "/files", "/dns", "/service", "/service/stop"} {
		if !IsControlPath(p) {
			t.Errorf("%s debería ser de control", p)
		}
	}
	for _, p := range []string{"/", "/mcp", "/mcp/resync", "/resyncx", "/executor", "/healthz", "/sse", "/services"} {
		if IsControlPath(p) {
			t.Errorf("%s no debería ser de control", p)
		}
	}
}

// Cada /resync sube la generación y la deja en el fichero que vigilan los
// procesos (#175).
func TestResyncSubeLaGeneracion(t *testing.T) {
	falsos(t, nil, nil)
	ent := bytes.Repeat([]byte{7}, api.GuestResyncEntropy)
	for want := uint64(1); want <= 2; want++ {
		rr := postResync(t, cuerpo(t, time.Now().UnixNano(), ent))
		if rr.Code != http.StatusOK {
			t.Fatalf("resync %d: %d %s", want, rr.Code, rr.Body)
		}
		var res api.GuestResyncResult
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || res.Generation != want {
			t.Fatalf("resync %d: generation %d (%v), quiero %d", want, res.Generation, err, want)
		}
		esperarSegundoTiempo(t)
		b, err := os.ReadFile(generationFile)
		if err != nil || string(b) != fmt.Sprintf("%d\n", want) {
			t.Fatalf("fichero de generación = %q (%v), quiero %d", b, err, want)
		}
	}
}

func cuerpoKind(t *testing.T, nano int64, kind string) string {
	b, err := json.Marshal(api.GuestResync{UnixNano: nano, Entropy: bytes.Repeat([]byte{1}, api.GuestResyncEntropy), Restore: kind})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Tras un arranque en frío el reloj se pone siempre (el RTC va a segundos),
// pero no es una restauración: ni sube la generación ni renueva identidad.
func TestResyncArranqueNoCuentaComoRestauracion(t *testing.T) {
	reloj, ent := falsos(t, nil, nil)
	generation = 0
	host := time.Now().Add(400 * time.Millisecond)
	rr := postResync(t, cuerpoKind(t, host.UnixNano(), ResyncBoot))
	if rr.Code != http.StatusOK {
		t.Fatalf("código %d: %s", rr.Code, rr.Body)
	}
	if !reloj.Equal(host) || len(*ent) == 0 {
		t.Fatalf("reloj = %v (quería %v), entropía %d bytes", reloj, host, len(*ent))
	}
	var res api.GuestResyncResult
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if res.Generation != 0 || generation != 0 || len(res.Renewed) != 0 {
		t.Fatalf("generation %d/%d renewed %v: a boot is not a restore", res.Generation, generation, res.Renewed)
	}
	if _, err := os.Stat(generationFile); !os.IsNotExist(err) {
		t.Fatalf("wrote %s: %v", generationFile, err)
	}
}

// Tras reanudar, un reloj que va bien no se toca (solo sumaría lo que tardó la
// petición); uno que se quedó atrás (kling-hv para el contador), sí.
func TestResyncReanudarSoloSiHaceFalta(t *testing.T) {
	reloj, _ := falsos(t, nil, nil)
	generation = 0
	rr := postResync(t, cuerpoKind(t, time.Now().UnixNano(), ResyncResume))
	if rr.Code != http.StatusOK {
		t.Fatalf("código %d: %s", rr.Code, rr.Body)
	}
	if !reloj.IsZero() {
		t.Fatalf("set the clock to %v with no skew", reloj)
	}
	host := time.Now().Add(2 * time.Second)
	rr = postResync(t, cuerpoKind(t, host.UnixNano(), ResyncResume))
	var res api.GuestResyncResult
	_ = json.Unmarshal(rr.Body.Bytes(), &res)
	if !reloj.Equal(host) || res.SkewMS < 1900 {
		t.Fatalf("reloj = %v (quería %v), skew %d ms", reloj, host, res.SkewMS)
	}
	if generation != 0 {
		t.Fatalf("generation %d: a resume is not a restore", generation)
	}
}

// El agente anuncia que entiende los resync que no son restauraciones.
func TestCapsAnunciaResyncReloj(t *testing.T) {
	if !slices.Contains((&Agent{}).Caps(), CapResyncClock) {
		t.Fatalf("caps %v without %s", (&Agent{}).Caps(), CapResyncClock)
	}
}

// fifoGeneracion deja en tmpGeneracion(generationFile, 1) una tubería: escribir la
// generación se queda esperando a que alguien la lea, y así el test controla
// cuándo acaba el paso lento sin tocar el código.
func fifoGeneracion(t *testing.T) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(generationFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(tmpGeneracion(generationFile, 1), 0o644); err != nil {
		t.Skipf("sin mkfifo: %v", err)
	}
	abrirTuberiaGeneracion(t)
}

// abrirTuberiaGeneracion hace que el agente abra la tubería que dejó el test en
// el temporal, en vez de quitarla y crear un fichero.
func abrirTuberiaGeneracion(t *testing.T) {
	viejo := crearTmpGeneracion
	crearTmpGeneracion = func(p string) (*os.File, error) { return os.OpenFile(p, os.O_WRONLY, 0) }
	t.Cleanup(func() { crearTmpGeneracion = viejo })
}

// La respuesta no espera a lo lento: con la escritura de la generación
// bloqueada, /resync contesta igual (entropía y reloj ya están puestos).
func TestResyncRespondeAntesDeLoLento(t *testing.T) {
	reloj, ent := falsos(t, nil, nil)
	fifoGeneracion(t)
	semilla := bytes.Repeat([]byte{3}, api.GuestResyncEntropy)
	host := time.Now().Add(time.Minute)

	hecho := make(chan *httptest.ResponseRecorder, 1)
	go func() { hecho <- postResync(t, cuerpo(t, host.UnixNano(), semilla)) }()
	// Pase lo que pase, se libera la tubería para que nada quede colgado.
	t.Cleanup(func() {
		if f, err := os.Open(tmpGeneracion(generationFile, 1)); err == nil {
			_, _ = io.Copy(io.Discard, f)
			f.Close()
		}
	})
	select {
	case rr := <-hecho:
		if rr.Code != http.StatusOK {
			t.Fatalf("código %d: %s", rr.Code, rr.Body)
		}
		var res api.GuestResyncResult
		if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || res.Generation != 1 {
			t.Fatalf("generation %d (%v), quiero 1", res.Generation, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("/resync espera a escribir el fichero de generación antes de contestar")
	}
	if !reloj.Equal(host) || !bytes.Equal(*ent, semilla) {
		t.Fatal("la respuesta llegó sin reloj o sin entropía")
	}
}

// esperarSegundoTiempo bloquea hasta que acaba lo que /resync hace tras
// contestar (la puerta abierta y resyncMu suelto).
func esperarSegundoTiempo(t *testing.T) {
	t.Helper()
	hecho := make(chan struct{})
	go func() { resyncMu.Lock(); defer resyncMu.Unlock(); close(hecho) }()
	select {
	case <-hecho:
	case <-time.After(5 * time.Second):
		t.Fatal("el segundo tiempo de /resync no acaba")
	}
	if puertaResync.Cerrada() {
		t.Fatal("la puerta sigue cerrada tras el segundo tiempo")
	}
}

// pasosFalsos sustituye los pasos del segundo tiempo; cada uno cuenta que se
// llamó y espera a que el test lo suelte con el canal.
func pasosFalsos(t *testing.T, suelta <-chan struct{}) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	r, c, l := renovarIdentidad, cortarProcesos, limpiarFondo
	renovarIdentidad = func() []string { n.Add(1); <-suelta; return nil }
	cortarProcesos = func() int { n.Add(1); return 0 }
	limpiarFondo = func() int { n.Add(1); return 0 }
	t.Cleanup(func() { renovarIdentidad, cortarProcesos, limpiarFondo = r, c, l })
	return &n
}

func cuerpoInstancia(t *testing.T) string {
	b, err := json.Marshal(api.GuestResync{UnixNano: time.Now().UnixNano(),
		Entropy: bytes.Repeat([]byte{5}, api.GuestResyncEntropy), Restore: api.ResyncInstance})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Con el paso diferido bloqueado, la respuesta llega; un exec (una ruta
// envuelta) no entra hasta que la puerta se abre; y dos resync no se pisan.
func TestResyncPuertaRetieneRutasYSerializa(t *testing.T) {
	falsos(t, nil, nil)
	suelta := make(chan struct{})
	n := pasosFalsos(t, suelta)

	rr := postResync(t, cuerpoInstancia(t)) // vuelve con el segundo tiempo colgado
	if rr.Code != http.StatusOK {
		t.Fatalf("código %d: %s", rr.Code, rr.Body)
	}
	var res api.GuestResyncResult
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || len(res.Renewed) != 0 || res.Generation != 1 {
		t.Fatalf("respuesta %+v (%v): Renewed debe ir vacío y la generación en 1", res, err)
	}
	if !puertaResync.Cerrada() {
		t.Fatal("la puerta debería estar cerrada mientras acaba el segundo tiempo")
	}

	entro := make(chan struct{})
	exec := trasResync(func(w http.ResponseWriter, r *http.Request) { close(entro) })
	go exec(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/exec", nil))
	segundo := make(chan *httptest.ResponseRecorder, 1)
	go func() { segundo <- postResync(t, cuerpoInstancia(t)) }()

	select {
	case <-entro:
		t.Fatal("el exec entró con la puerta cerrada")
	case <-segundo:
		t.Fatal("el segundo resync empezó antes de acabar el primero")
	case <-time.After(200 * time.Millisecond):
	}
	close(suelta)
	select {
	case <-entro:
	case <-time.After(5 * time.Second):
		t.Fatal("el exec no entró al abrirse la puerta")
	}
	select {
	case rr := <-segundo:
		var r2 api.GuestResyncResult
		if json.Unmarshal(rr.Body.Bytes(), &r2) != nil || r2.Generation != 2 {
			t.Fatalf("segundo resync: %d %s", rr.Code, rr.Body)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("el segundo resync no contestó")
	}
	esperarSegundoTiempo(t)
	if n.Load() != 6 {
		t.Fatalf("pasos diferidos = %d, quería 6 (3 por resync)", n.Load())
	}
}

// Un resync que falla antes de contestar no deja la puerta cerrada.
func TestResyncFalloNoDejaLaPuertaCerrada(t *testing.T) {
	falsos(t, nil, errors.New("sin entropía"))
	if rr := postResync(t, cuerpoInstancia(t)); rr.Code != http.StatusInternalServerError {
		t.Fatalf("código %d", rr.Code)
	}
	esperarSegundoTiempo(t)
}

// GET /resync devuelve el cronómetro del último, con el segundo tiempo al acabar.
func TestResyncGetDevuelveTiempos(t *testing.T) {
	falsos(t, nil, nil)
	pasosFalsos(t, func() chan struct{} { c := make(chan struct{}); close(c); return c }())
	postResync(t, cuerpoInstancia(t))
	esperarSegundoTiempo(t)
	rr := httptest.NewRecorder()
	ResyncHandler()(rr, httptest.NewRequest(http.MethodGet, api.GuestResyncPath, nil))
	var tt ResyncTiempos
	if err := json.Unmarshal(rr.Body.Bytes(), &tt); err != nil || rr.Code != 200 {
		t.Fatalf("GET: %d %v", rr.Code, err)
	}
	if tt.Restore != api.ResyncInstance || !tt.Diferido || tt.Critico <= 0 || tt.DiferidoUS < 0 {
		t.Fatalf("tiempos inesperados: %+v", tt)
	}
}
