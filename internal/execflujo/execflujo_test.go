package execflujo_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/juan52878911/kindling/internal/execflujo"
	"github.com/juan52878911/kindling/pkg/api"
)

func TestEscribirComoJSON(t *testing.T) {
	for _, n := range []int{1, 2, 3, 1000, 32 << 10} {
		for _, stream := range []string{"stdout", "stderr"} {
			ev := api.ExecEvent{Stream: stream, Data: bytes.Repeat([]byte{0xfb, 0xff, '<'}, n)[:n]}
			var want bytes.Buffer
			if err := json.NewEncoder(&want).Encode(ev); err != nil {
				t.Fatal(err)
			}
			if got := execflujo.Escribir(nil, ev.Stream, ev.Data); !bytes.Equal(got, want.Bytes()) {
				t.Fatalf("%q; json.Encoder da %q", got, want.Bytes())
			}
		}
	}
}

// Lo que Leer acepta lo acepta encoding/json, y con el mismo resultado.
func FuzzLeer(f *testing.F) {
	for _, s := range []string{
		`{"stream":"stdout","data":"aG9sYQ=="}`, `{"stream":"stderr","data":""}`,
		"{\"stream\":\"stdout\",\"data\":\"aG9s\nYQ==\"}", "{\"stream\":\"stdout\",\"data\":\"aG9s\rYQ==\"}",
		`{"stream":"stdout","data":"aG9sYQ"}`, `{"stream":"stdout","data":"aG9sYQ==","exit":0}`,
		`{"stream":"stdout","data":"aG9sYQ==","data":"aG9s"}`, `{"stream":"otro","data":"aG9s"}`,
		`{"stream":"stdout","data":"aG9sYR=="}`, `{"exit":0}`, `{"stream":"stdout","data":"\u0061G9s"}`,
	} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, line []byte) {
		stream, data, ok := execflujo.Leer([]byte("antes"), line)
		if !ok {
			return
		}
		var ev api.ExecEvent
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatalf("Leer acepta %q y encoding/json no: %v", line, err)
		}
		if ev.Stream != stream || "antes"+string(ev.Data) != string(data) || ev.Exit != nil || ev.Error != "" {
			t.Fatalf("%q: Leer da %q %q; encoding/json, %+v", line, stream, data, ev)
		}
	})
}
