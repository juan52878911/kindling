package guest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAjustarInformeLibres(t *testing.T) {
	viejo := ordenInformePath
	t.Cleanup(func() { ordenInformePath = viejo })
	ordenInformePath = filepath.Join(t.TempDir(), "orden")
	ajustarInformeLibres("4") // kernel sin informe
	if _, err := os.Stat(ordenInformePath); err == nil {
		t.Fatal("creó el parámetro")
	}
	for valor, queda := range map[string]string{"4": "4", "": "10", "0": "0", "11": "10", "-1": "10", "x": "10"} {
		if err := os.WriteFile(ordenInformePath, []byte("10"), 0o600); err != nil {
			t.Fatal(err)
		}
		ajustarInformeLibres(valor)
		if b, _ := os.ReadFile(ordenInformePath); string(b) != queda {
			t.Errorf("%q: quedó %q, quería %q", valor, b, queda)
		}
	}
}
