package machine

import (
	"os"
	"path/filepath"
	"testing"
)

// contarEnCache y paginasEnCache tienen que contar lo mismo: con la primera se
// decide no preguntar a la segunda.
func TestContarEnCacheComoMincore(t *testing.T) {
	pag := int64(os.Getpagesize())
	f, err := os.Create(filepath.Join(t.TempDir(), "mem"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tam := 64*pag + 100 // la última página, a medias
	if err := f.Truncate(tam); err != nil {
		t.Fatal(err)
	}
	if _, ok := contarEnCache(f, 0, tam); !ok {
		t.Skip("sin cachestat")
	}
	ver := func(cuando string) {
		t.Helper()
		for _, r := range [][2]int64{{0, tam}, {0, pag}, {8 * pag, 24 * pag}, {63 * pag, tam}} {
			n, ok := contarEnCache(f, r[0], r[1])
			var m int64
			for _, v := range paginasEnCache(f, r[0], r[1]) {
				m += int64(v & 1)
			}
			if !ok || n != m {
				t.Errorf("%s, %v: cachestat %d %v, mincore %d", cuando, r, n, ok, m)
			}
			falta := int64(0)
			for _, h := range faltanEnCache(f, r[0], r[1]) {
				falta += (h.fin - h.ini + pag - 1) / pag
			}
			if total := (r[1] - r[0] + pag - 1) / pag; falta != total-m {
				t.Errorf("%s, %v: faltan %d páginas de %d con %d en la caché", cuando, r, falta, total, m)
			}
		}
	}
	ver("vacía")
	if _, err := f.WriteAt(make([]byte, 10*pag), 10*pag); err != nil {
		t.Fatal(err)
	}
	ver("con diez páginas")
	if _, err := f.WriteAt(make([]byte, tam), 0); err != nil {
		t.Fatal(err)
	}
	ver("entera")
}
