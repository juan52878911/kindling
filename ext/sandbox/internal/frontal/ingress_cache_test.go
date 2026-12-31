package frontal

import (
	"sync"
	"testing"
	"time"
)

func lecturasDe(f *falso) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lecturas
}

// Un subdominio cuyo sandbox no existe se recuerda un momento: antes cada
// petición, también sin credencial, volvía a preguntar al host.
func TestIngresoCacheNegativa(t *testing.T) {
	b := montarIngreso(t, nil)
	b.id = "a/noexiste"
	antes := lecturasDe(b.f)
	for range 5 {
		if resp, _ := b.get(t, 3000, "/", nil); resp.StatusCode == 200 {
			t.Fatalf("sandbox que no existe = %d", resp.StatusCode)
		}
	}
	if n := lecturasDe(b.f) - antes; n != 1 {
		t.Errorf("%d lecturas para 5 peticiones al mismo id ausente, quería 1", n)
	}
}

// Las peticiones que llegan a la vez sin entrada en la caché comparten una
// lectura en vez de lanzar una cada una.
func TestIngresoLecturaUnica(t *testing.T) {
	b := montarIngreso(t, nil)
	espera, empezada := make(chan struct{}), make(chan struct{})
	b.f.mu.Lock()
	b.f.lecturaEspera, b.f.lecturaEmpezada = espera, empezada
	b.f.mu.Unlock()
	antes := lecturasDe(b.f)
	var wg sync.WaitGroup
	codigos := make([]int, 8)
	for i := range codigos {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, _ := b.get(t, 3000, "/", nil)
			codigos[i] = resp.StatusCode
		}()
	}
	<-empezada
	time.Sleep(200 * time.Millisecond)
	n := lecturasDe(b.f) - antes
	close(espera)
	wg.Wait()
	if n != 1 {
		t.Errorf("%d lecturas a la vez del mismo sandbox, quería 1", n)
	}
	for i, c := range codigos {
		if c != 401 {
			t.Errorf("petición %d = %d, quería 401 (sin token)", i, c)
		}
	}
}

// Borrar el sandbox (olvidar) no deja que una lectura anterior lo resucite, y
// un id que estaba en la caché negativa vuelve a mirarse tras olvidar.
func TestIngresoCacheNegativaSeOlvida(t *testing.T) {
	b := montarIngreso(t, nil)
	real := b.id
	b.id = "a/noexiste"
	if resp, _ := b.get(t, 3000, "/", nil); resp.StatusCode == 200 {
		t.Fatalf("ausente = %d", resp.StatusCode)
	}
	b.s.ingreso.olvidar(b.id)
	antes := lecturasDe(b.f)
	b.get(t, 3000, "/", nil)
	if n := lecturasDe(b.f) - antes; n != 1 {
		t.Errorf("tras olvidar, %d lecturas; quería 1 (la caché negativa debía irse)", n)
	}
	b.id = real
	if resp, _ := b.get(t, 3000, "/", nil); resp.StatusCode != 401 {
		t.Errorf("el sandbox real = %d, quería 401", resp.StatusCode)
	}
}

// El id del subdominio llega sin credencial y puede llevar cualquier byte: el
// que no tiene forma de id no llega al daemon como ruta.
func TestIngresoIDRaroNoLlegaAlDaemon(t *testing.T) {
	b := montarIngreso(t, nil)
	for _, ref := range []string{"..", "../info", "x/y", "x?y"} {
		b.id = "a/" + ref
		antes := lecturasDe(b.f)
		if resp, _ := b.get(t, 3000, "/", nil); resp.StatusCode != 404 && resp.StatusCode != 401 {
			t.Errorf("%q = %d", ref, resp.StatusCode)
		}
		if n := lecturasDe(b.f) - antes; n != 0 {
			t.Errorf("%q llegó al daemon", ref)
		}
	}
}
