package guest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// streamExec llama al handler y devuelve la salida por flujo y el evento final.
func streamExec(t *testing.T, req api.ExecRequest) (stdout, stderr string, final api.ExecEvent, events int) {
	t.Helper()
	body, _ := json.Marshal(req)
	rec := httptest.NewRecorder()
	StreamExecHandler(nil)(rec, httptest.NewRequest(http.MethodPost, "/exec/stream", bytes.NewReader(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var so, se strings.Builder
	sc := bufio.NewScanner(rec.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		var ev api.ExecEvent
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("bad event %q: %v", sc.Text(), err)
		}
		events++
		switch {
		case ev.Stream == "stdout":
			so.Write(ev.Data)
		case ev.Stream == "stderr":
			se.Write(ev.Data)
		default:
			final = ev
		}
	}
	return so.String(), se.String(), final, events
}

func TestStreamExecSeparaFlujosYDevuelveElCodigo(t *testing.T) {
	so, se, fin, _ := streamExec(t, api.ExecRequest{Cmd: []string{"sh", "-c", "echo out; echo err >&2; exit 3"}})
	if so != "out\n" || se != "err\n" {
		t.Fatalf("stdout %q stderr %q", so, se)
	}
	if fin.Exit == nil || *fin.Exit != 3 || fin.Error != "" {
		t.Fatalf("final %+v", fin)
	}
}

func TestStreamExecStdinEntornoYDirectorio(t *testing.T) {
	dir := t.TempDir()
	so, _, fin, _ := streamExec(t, api.ExecRequest{
		Cmd:   []string{"sh", "-c", `read x; echo "$x $FOO $(pwd -P)"`},
		Stdin: []byte("hola\n"), Env: []string{"FOO=bar"}, Dir: dir,
	})
	if fin.Exit == nil || *fin.Exit != 0 {
		t.Fatalf("final %+v", fin)
	}
	if !strings.HasPrefix(so, "hola bar /") || !strings.HasSuffix(so, filepath.Base(dir)+"\n") {
		t.Fatalf("stdout %q", so)
	}
}

func TestStreamExecTruncaSinMatarAlProceso(t *testing.T) {
	// 200 KiB por stdout con un tope de 10 KiB: se cortan los datos, no el
	// proceso, que termina con 0 y lo dice después.
	so, _, fin, _ := streamExec(t, api.ExecRequest{
		Cmd:            []string{"sh", "-c", "head -c 204800 /dev/zero; echo fin >&2"},
		MaxOutputBytes: 10 << 10,
	})
	if len(so) != 10<<10 {
		t.Fatalf("stdout %d bytes, want %d", len(so), 10<<10)
	}
	if fin.Exit == nil || *fin.Exit != 0 || !fin.Truncated {
		t.Fatalf("final %+v", fin)
	}
}

func TestStreamExecPlazoMataAlGrupo(t *testing.T) {
	start := time.Now()
	// El sleep hijo de sh sostiene la tubería: si solo se matara a sh, Wait
	// esperaría los 30 s.
	_, _, fin, _ := streamExec(t, api.ExecRequest{Cmd: []string{"sh", "-c", "sleep 30; echo nunca"}, TimeoutSeconds: 1})
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("took %s: the timeout didn't kill the group", d)
	}
	if !fin.TimedOut || fin.Exit == nil || *fin.Exit == 0 {
		t.Fatalf("final %+v", fin)
	}
}

func TestStreamExecNoEjecutableEsError(t *testing.T) {
	_, _, fin, _ := streamExec(t, api.ExecRequest{Cmd: []string{"/no/existe"}})
	if fin.Error == "" || fin.Exit != nil {
		t.Fatalf("final %+v", fin)
	}
}

func TestStreamExecRechazaLimites(t *testing.T) {
	for _, req := range []api.ExecRequest{
		{},
		{Cmd: []string{"true"}, TimeoutSeconds: 3601},
		{Cmd: []string{"true"}, MaxOutputBytes: api.ExecMaxOutput + 1},
		{Cmd: []string{"true"}, Stdin: make([]byte, api.ExecMaxStdin+1)},
	} {
		body, _ := json.Marshal(req)
		rec := httptest.NewRecorder()
		StreamExecHandler(nil)(rec, httptest.NewRequest(http.MethodPost, "/exec/stream", bytes.NewReader(body)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%+v: status %d, want 400", req.TimeoutSeconds, rec.Code)
		}
	}
}

func eventosDe(t *testing.T, rec *httptest.ResponseRecorder) (evs []api.ExecEvent) {
	t.Helper()
	for _, l := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n") {
		var ev api.ExecEvent
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("bad event %q: %v", l, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

// El primer trozo sale en el acto; los que llegan pegados se juntan sin perder
// ni un byte ni el orden entre los dos flujos, y el final va detrás de todos.
func TestSalidaJuntaLosTrozosPequeños(t *testing.T) {
	pausaEntreEnvios = time.Hour
	defer func() { pausaEntreEnvios = time.Millisecond }()
	rec := httptest.NewRecorder()
	e := newEmitter(rec)
	so, se := &streamWriter{out: e, stream: "stdout", left: 1 << 20}, &streamWriter{out: e, stream: "stderr", left: 1 << 20}
	so.Write([]byte("ya"))
	if evs := eventosDe(t, rec); len(evs) != 1 || string(evs[0].Data) != "ya" {
		t.Fatalf("el primer trozo no salió solo y en el acto: %+v", evs)
	}
	var quiere strings.Builder
	for i := range 100 {
		b := []byte{byte(i), '\n'}
		so.Write(b)
		quiere.Write(b)
	}
	se.Write([]byte("mal"))
	so.Write([]byte("fin"))
	uno := 1
	e.emit(api.ExecEvent{Exit: &uno})
	evs := eventosDe(t, rec)
	if len(evs) != 5 || evs[4].Exit == nil {
		t.Fatalf("%d eventos: %+v", len(evs), evs)
	}
	for i, q := range []api.ExecEvent{{Stream: "stdout", Data: []byte("ya")}, {Stream: "stdout", Data: []byte(quiere.String())},
		{Stream: "stderr", Data: []byte("mal")}, {Stream: "stdout", Data: []byte("fin")}} {
		if evs[i].Stream != q.Stream || !bytes.Equal(evs[i].Data, q.Data) {
			t.Errorf("evento %d: %s %q", i, evs[i].Stream, evs[i].Data)
		}
	}
}

// Ningún evento pasa de chunkSize, y lo que llena uno no espera.
func TestSalidaNoPasaDelTrozo(t *testing.T) {
	pausaEntreEnvios = time.Hour
	defer func() { pausaEntreEnvios = time.Millisecond }()
	rec := httptest.NewRecorder()
	e := newEmitter(rec)
	w := &streamWriter{out: e, stream: "stdout", left: 1 << 20}
	datos := bytes.Repeat([]byte("0123456789"), 10000)
	w.Write(datos[:1])
	w.Write(datos[1:1000])
	w.Write(datos[1000:])
	var junto []byte
	for _, ev := range eventosDe(t, rec) {
		if len(ev.Data) > chunkSize {
			t.Errorf("un evento de %d bytes", len(ev.Data))
		}
		junto = append(junto, ev.Data...)
	}
	if !bytes.Equal(junto, datos) {
		t.Errorf("llegaron %d bytes de %d, o cambiados", len(junto), len(datos))
	}
}

// Un trozo que espera sale solo aunque el comando calle, y tras un fallo de
// escritura no se insiste.
func TestSalidaNoSeQuedaEsperando(t *testing.T) {
	w := &escritorConPlazo{ResponseRecorder: httptest.NewRecorder()}
	e := newEmitter(w)
	e.salida("stdout", []byte("a"))
	e.ultimo = time.Now().Add(20 * time.Millisecond) // el segundo tiene que esperar
	e.salida("stdout", []byte("b"))
	escrituras := func() int { e.mu.Lock(); defer e.mu.Unlock(); return w.n }
	if n := escrituras(); n != 1 {
		t.Fatalf("escrituras = %d: el segundo trozo no esperó", n)
	}
	for limite := time.Now().Add(5 * time.Second); escrituras() < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(limite) {
			t.Fatal("el trozo pequeño se quedó esperando")
		}
	}
	e.mu.Lock()
	w.falla, e.ultimo = true, time.Time{}
	e.mu.Unlock()
	e.salida("stdout", []byte("c"))
	e.salida("stderr", []byte("d"))
	if n := escrituras(); n != 3 {
		t.Fatalf("escrituras = %d, quería 3", n)
	}
}
