package machine

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juan52878911/kindling/pkg/api"
)

// Con el espejo hecho tras el commit (espejarMemoria), el thaw no copia nada:
// clona el espejo y escribe el diff. Sin él, el thaw paga la copia entera, y
// lo dice en sus tiempos.
func TestEspejoTrasCommitAhorraLaCopiaDelThaw(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	diff := filepath.Join(root, "diff")
	escribirPaginas(t, diff, nil, paginaDe('D'))

	src := escribirMemoriaDorada(t, root, "con", paginaDe('A'), paginaDe('B'))
	montarAlmacen(t, a)
	if hecho, err := a.espejarMemoria(context.Background(), "con", src, 0); err != nil || !hecho {
		t.Fatalf("espejarMemoria: %v, %v", hecho, err)
	}
	antes := f.copias.Load()
	if antes != 1 {
		t.Fatalf("copias=%d tras espejar: el espejo es una copia", antes)
	}
	var tm tiemposMemoria
	if _, err := a.memoriaInstancia(context.Background(), "con", src, diff, "copia1", 0, &tm); err != nil {
		t.Fatal(err)
	}
	if n := f.copias.Load() - antes; n != 0 {
		t.Errorf("el thaw copió %d veces con el espejo ya hecho", n)
	}

	// Sin espejo previo: el thaw lo copia (el camino perezoso sigue).
	src2 := escribirMemoriaDorada(t, root, "sin", paginaDe('A'))
	antes = f.copias.Load()
	if _, err := a.memoriaInstancia(context.Background(), "sin", src2, diff, "copia2", 0, &tm); err != nil {
		t.Fatal(err)
	}
	if n := f.copias.Load() - antes; n != 1 {
		t.Errorf("sin espejo previo el thaw tenía que copiarlo una vez, copió %d", n)
	}
}

// Mientras el espejo se copia, el almacén no está bloqueado: un run -from
// clona, barrer no se lleva el temporal, y un thaw que lo necesita espera a
// esa copia en vez de hacer otra.
func TestEspejoEnCursoNoBloqueaElAlmacen(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	empezo, soltar := make(chan struct{}), make(chan struct{})
	var copiasMem atomic.Int32
	copiar := a.copiar
	a.copiar = func(ctx context.Context, src, dst string) error {
		err := copiar(ctx, src, dst)
		// La primera copia del espejo se queda a medias (el temporal ya
		// existe) hasta que la prueba la suelte.
		if strings.HasSuffix(dst, sufijoBaseMemoria) && copiasMem.Add(1) == 1 {
			close(empezo)
			<-soltar
		}
		return err
	}
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'), paginaDe('B'))
	ov := escribirDorado(t, root, "dorado", "disco")
	montarAlmacen(t, a)
	espejado := make(chan error, 1)
	go func() {
		_, err := a.espejarMemoria(context.Background(), "dorado", src, 0)
		espejado <- err
	}()
	<-empezo

	hecho := make(chan error, 1)
	go func() {
		_, err := a.clonarInstancia(context.Background(), "dorado", ov, "otra", 0)
		hecho <- err
	}()
	select {
	case err := <-hecho:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(soltar)
		t.Fatal("un run -from esperó a la copia del espejo")
	}
	a.barrer(func(id string) bool { return true }, func(s string) string {
		return filepath.Join(root, "snapshots", s, "overlay.ext4")
	}, func(s string) string {
		return filepath.Join(root, "snapshots", s, "mem.file")
	})
	tmps, _ := filepath.Glob(filepath.Join(root, "cow", "bases", "dorado", ".tmp-*"+sufijoBaseMemoria))
	if len(tmps) != 1 {
		t.Errorf("barrer se llevó el temporal del espejo en curso: %v", tmps)
	}

	diff := filepath.Join(root, "diff")
	escribirPaginas(t, diff, nil, paginaDe('D'))
	thaw := make(chan error, 1)
	var tm tiemposMemoria
	go func() {
		_, err := a.memoriaInstancia(context.Background(), "dorado", src, diff, "copia", 0, &tm)
		thaw <- err
	}()
	select {
	case err := <-thaw:
		t.Fatalf("el thaw no esperó al espejo en curso: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(soltar)
	if err := <-espejado; err != nil {
		t.Fatal(err)
	}
	if err := <-thaw; err != nil {
		t.Fatal(err)
	}
	if n := copiasMem.Load(); n != 1 {
		t.Errorf("el espejo se copió %d veces", n)
	}
	if tm.espejo < 40*time.Millisecond {
		t.Errorf("la espera al espejo (%s) tenía que contar como mirror", tm.espejo)
	}
}

// montarAlmacen deja el almacén falso creado y montado, como tras el primer
// run -from.
func montarAlmacen(t *testing.T, a *almacenCoW) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := a.preparar(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
}

// En un daemon recién instalado el almacén aún no existe al guardar el primer
// dorado: el espejo lo crea y lo monta (lo habría hecho igual el primer run
// -from) en vez de dejarle la copia entera al primer thaw.
func TestEspejarMemoriaCreaElAlmacenQueAunNoExiste(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	src := escribirMemoriaDorada(t, root, "dorado", paginaDe('A'))
	hecho, err := a.espejarMemoria(context.Background(), "dorado", src, 0)
	if err != nil || !hecho {
		t.Fatalf("espejarMemoria con el almacén aún sin crear: %v, %v", hecho, err)
	}
	if f.creados.Load() != 1 || f.montajes.Load() != 1 || f.copias.Load() != 1 {
		t.Errorf("creó %d, montó %d, copió %d; quería 1, 1, 1", f.creados.Load(), f.montajes.Load(), f.copias.Load())
	}
	if e := espejosHechos(t, root, "dorado"); len(e) != 1 {
		t.Errorf("espejos: %v", e)
	}
}

// Sin el almacén en uso (otro modo de copia), el commit no lo crea ni espeja
// nada: un daemon que no usa almacén no reserva uno.
func TestCommitSinModoStoreNoCreaElAlmacen(t *testing.T) {
	m, f := managerConAlmacen(t, "c0aa170000000023", "dorado")
	f.creados.Store(0)
	f.montajes.Store(0)
	m.alm.mu.Lock()
	m.alm.montado = false
	m.alm.mu.Unlock()
	m.cow.modo = cowModoCopy
	if _, err := m.Commit(context.Background(), "c0aa170000000023", "dorado", false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if f.creados.Load() != 0 || f.montajes.Load() != 0 || f.copias.Load() != 0 {
		t.Errorf("creó %d, montó %d, copió %d fuera del modo store", f.creados.Load(), f.montajes.Load(), f.copias.Load())
	}
	if e := espejosHechos(t, m.root, "dorado"); len(e) != 0 {
		t.Errorf("espejos fuera del modo store: %v", e)
	}
}

// El commit del primer dorado de un daemon recién instalado, en modo store y
// sin almacén todavía: lo crea en segundo plano y deja el espejo hecho.
func TestCommitCreaElAlmacenYEspeja(t *testing.T) {
	m, f := managerConAlmacen(t, "c0aa170000000024", "dorado")
	// Como recién instalado: ni imagen ni montaje.
	m.alm.mu.Lock()
	m.alm.montado, f.montado = false, false
	_ = os.Remove(m.alm.img)
	m.alm.mu.Unlock()
	f.creados.Store(0)
	if _, err := m.Commit(context.Background(), "c0aa170000000024", "dorado", false); err != nil {
		t.Fatal(err)
	}
	plazo := time.Now().Add(5 * time.Second)
	for len(espejosHechos(t, m.root, "dorado")) == 0 {
		if time.Now().After(plazo) {
			t.Fatal("el commit no creó el almacén ni espejó la memoria")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := f.creados.Load(); n != 1 {
		t.Errorf("almacenes creados: %d", n)
	}
}

// Si el commit no puede crear el almacén (sin módulo, sin mkfs, sin sitio),
// el modo pasa ya a copy con el motivo: no se queda "pendiente" hasta el
// primer run -from, que solo repetiría el mismo error.
func TestCommitSinPoderCrearElAlmacenDegrada(t *testing.T) {
	m, f := managerConAlmacen(t, "c0aa170000000025", "dorado")
	m.alm.mu.Lock()
	m.alm.montado, f.montado = false, false
	_ = os.Remove(m.alm.img)
	f.falloCrear = errors.New("mkfs.btrfs: not found")
	m.alm.mu.Unlock()
	if _, err := m.Commit(context.Background(), "c0aa170000000025", "dorado", false); err != nil {
		t.Fatal(err)
	}
	plazo := time.Now().Add(5 * time.Second)
	for m.cow.actual() != cowModoCopy {
		if time.Now().After(plazo) {
			t.Fatalf("el modo sigue en %q tras fallar la creación del almacén", m.cow.actual())
		}
		time.Sleep(5 * time.Millisecond)
	}
	info := m.CoWInfo()
	if info.Pending || !strings.Contains(info.Reason, "mkfs.btrfs: not found") {
		t.Errorf("CoWInfo: pending=%v reason=%q", info.Pending, info.Reason)
	}
}

// managerConAlmacen es un Manager de prueba con el almacén falso montado y
// en modo store, y una plantilla running con un VMM falso que, al volcar,
// deja una memoria dorada con datos.
func managerConAlmacen(t *testing.T, id, snap string) (*Manager, *almacenFalso) {
	t.Helper()
	if !congelarEnDiff() {
		t.Skip("sin congelado diferencial en esta plataforma")
	}
	puedePerforar(t)
	m := newTestManager(t)
	t.Setenv("KLING_MIN_FREE_DISK_MIB", "0")
	f := &almacenFalso{}
	m.alm = nuevoAlmacenFalso(t, m.root, f)
	m.cow.modo = cowModoStore
	montarAlmacen(t, m.alm)
	falso := plantillaSinProceso(t, m, id)
	if err := os.WriteFile(m.KernelPath(), []byte("vmlinux de prueba"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := m.snapDir(snap)
	falso.enGancho(func(metodo, ruta string) {
		if ruta == "/snapshot/create" {
			_ = os.WriteFile(filepath.Join(dir, "snap.file"), []byte("estado"), 0o644)
			mem := append(paginaDe('A'), paginaDe('B')...)
			_ = os.WriteFile(filepath.Join(dir, "mem.file"), mem, 0o644)
		}
	})
	return m, f
}

// El commit (save) lanza el espejo en segundo plano y el primer thaw de una
// copia congelada en diferencial ya no copia la memoria del dorado.
func TestCommitEspejaLaMemoriaYElThawNoCopia(t *testing.T) {
	m, f := managerConAlmacen(t, "c0aa170000000021", "dorado")
	if _, err := m.Commit(context.Background(), "c0aa170000000021", "dorado", false); err != nil {
		t.Fatal(err)
	}
	plazo := time.Now().Add(5 * time.Second)
	for len(espejosHechos(t, m.root, "dorado")) == 0 {
		if time.Now().After(plazo) {
			t.Fatal("el commit no espejó la memoria del dorado en segundo plano")
		}
		time.Sleep(5 * time.Millisecond)
	}

	id := "0123456789abcdef"
	dir := filepath.Join(m.root, "machines", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !sabeDeHuecos(t, dir) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	escribirPaginas(t, filepath.Join(dir, "mem.file"), nil, paginaDe('D'))
	antes := f.copias.Load()
	var tm tiemposMemoria
	base := filepath.Join(m.snapDir("dorado"), "mem.file")
	full, err := m.prepararMemoriaDesdeDiff(context.Background(), &api.Machine{ID: id, MemMiB: 1}, dir, base, &tm)
	if err != nil {
		t.Fatal(err)
	}
	if n := f.copias.Load() - antes; n != 0 {
		t.Errorf("el thaw copió %d veces con el espejo del commit hecho", n)
	}
	if fi, err := os.Lstat(full); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("la memoria no salió del almacén: %v", err)
	}
}

// El dorado temporal de un fork no se espeja: se borra en cuanto no quedan
// copias, y el espejo solo gastaría disco y E/S.
func TestCommitDeForkNoEspeja(t *testing.T) {
	m, f := managerConAlmacen(t, "c0aa170000000022", "fork-tmp")
	if _, err := m.commit(context.Background(), "c0aa170000000022", "fork-tmp", false, nil, false, true, agenteSinSondear); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if n := f.copias.Load(); n != 0 {
		t.Errorf("el commit de un fork copió %d veces", n)
	}
	if e := espejosHechos(t, m.root, "fork-tmp"); len(e) != 0 {
		t.Errorf("el commit de un fork dejó espejos: %v", e)
	}
}

func espejosHechos(t *testing.T, root, snap string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(root, "cow", "bases", snap, "[^.]*"+sufijoBaseMemoria))
	return m
}

// El desglose del thaw dice lo que costaron el almacén y el espejo, sin
// contarlos dos veces en la memoria.
func TestNotaFasesConEspejo(t *testing.T) {
	c := nuevoCrono("frozen")
	c.ultima = c.ultima.Add(-300 * time.Millisecond)
	c.marcaMemoria(tiemposMemoria{almacen: 20 * time.Millisecond, espejo: 250 * time.Millisecond})
	p := c.cerrar()
	if p.StoreMS < 19 || p.MirrorMS < 249 || p.MemoryMS < 25 || p.MemoryMS > 100 {
		t.Fatalf("fases: store %.1f mirror %.1f memory %.1f", p.StoreMS, p.MirrorMS, p.MemoryMS)
	}
	n := notaFases(p)
	for _, w := range []string{"store 20", "mirror 250", "memory "} {
		if !strings.Contains(n, w) {
			t.Errorf("%q no dice %q", n, w)
		}
	}
}

// El espejo por adelantado no se hace si dejaría el almacén por debajo de la
// mitad libre: lo hará, si hace falta, el primer thaw de una copia.
func TestEspejoPorAdelantadoSoloConSitio(t *testing.T) {
	root := t.TempDir()
	f := &almacenFalso{}
	a := nuevoAlmacenFalso(t, root, f)
	src := escribirMemoriaDorada(t, root, "justo", paginaDe('A'))
	montarAlmacen(t, a)
	a.libreAlmacen = func(string) (int64, int64, error) { return 1 << 30, 400 << 20, nil }
	if hecho, err := a.espejarMemoria(context.Background(), "justo", src, 0); err != nil || hecho {
		t.Fatalf("con el almacén por debajo de la mitad libre: hecho=%v err=%v; quería que lo dejara para el thaw", hecho, err)
	}
	if n := f.copias.Load(); n != 0 {
		t.Fatalf("copió %d veces sin sitio", n)
	}
	a.libreAlmacen = func(string) (int64, int64, error) { return 1 << 30, 900 << 20, nil }
	if hecho, err := a.espejarMemoria(context.Background(), "justo", src, 0); err != nil || !hecho {
		t.Fatalf("con sitio de sobra: hecho=%v err=%v", hecho, err)
	}
}

// La memoria que deja hecha el freeze (materializarFull) la toma el thaw
// una sola vez, y solo si sale del mismo diff: si el diff cambió, el thaw
// la rehace.
func TestFullHechoAlCongelar(t *testing.T) {
	if _, err := os.Stat(rutaArranque); err != nil {
		t.Skip("sin boot_id")
	}
	m, _ := managerConAlmacen(t, "c0aa170000000023", "dorado")
	if _, err := m.Commit(context.Background(), "c0aa170000000023", "dorado", false); err != nil {
		t.Fatal(err)
	}
	m.sueltas.Wait()
	id := "0123456789abcdee"
	dir := filepath.Join(m.root, "machines", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !sabeDeHuecos(t, dir) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	base := filepath.Join(m.snapDir("dorado"), "mem.file")
	mc := &api.Machine{ID: id, Name: "copia", MemMiB: 1, DiffBase: base}
	escribirPaginas(t, filepath.Join(dir, "mem.file"), nil, paginaDe('D'))

	ruta := m.materializarFull(context.Background(), mc, dir)
	if ruta == "" {
		t.Fatal("el freeze no dejó hecha la memoria")
	}
	if got := leerPaginas(t, ruta, 2); !bytes.Equal(got[0], paginaDe('A')) || !bytes.Equal(got[1], paginaDe('D')) {
		t.Error("la memoria hecha al congelar no es base + diff")
	}
	enlace := m.fullDeCongelar(mc, dir, base)
	if enlace == "" {
		t.Fatal("el thaw no tomó la memoria hecha al congelar")
	}
	if dst, err := os.Readlink(enlace); err != nil || dst != ruta {
		t.Errorf("enlace a %q (%v), quería %q", dst, err, ruta)
	}
	if m.fullDeCongelar(mc, dir, base) != "" {
		t.Error("la marca vale para un segundo thaw")
	}

	// Freeze otra vez, y el diff cambia antes del thaw: no casa.
	if m.materializarFull(context.Background(), mc, dir) == "" {
		t.Fatal("el segundo freeze no dejó hecha la memoria")
	}
	time.Sleep(10 * time.Millisecond)
	_ = os.Remove(filepath.Join(dir, "mem.file"))
	escribirPaginas(t, filepath.Join(dir, "mem.file"), nil, paginaDe('E'))
	if m.fullDeCongelar(mc, dir, base) != "" {
		t.Error("el thaw tomó una memoria hecha con otro diff")
	}
	full, err := m.prepararMemoriaDesdeDiff(context.Background(), mc, dir, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := leerPaginas(t, full, 2); !bytes.Equal(got[1], paginaDe('E')) {
		t.Error("el thaw rehecho no lleva el diff nuevo")
	}
	if _, err := os.Lstat(filepath.Join(m.alm.dirInstancia(id), marcaFullListo)); !os.IsNotExist(err) {
		t.Error("la marca sobrevivió a rehacer la memoria")
	}
}

// Un segundo freeze pone al día la memoria que cargó el thaw, en el mismo
// fichero; si no es la que cargó ese VMM, o no se puede, no la toca nadie más.
func TestFullAlDia(t *testing.T) {
	if _, err := os.Stat(rutaArranque); err != nil || !congelarEnDiff() {
		t.Skip("solo con freezes en diferencial")
	}
	m, _ := managerConAlmacen(t, "c0aa170000000024", "dorado")
	if _, err := m.Commit(context.Background(), "c0aa170000000024", "dorado", false); err != nil {
		t.Fatal(err)
	}
	m.sueltas.Wait()
	id := "0123456789abcdef"
	dir := filepath.Join(m.root, "machines", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !sabeDeHuecos(t, dir) || !huecosFiables(filepath.Dir(dir)) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	base := filepath.Join(m.snapDir("dorado"), "mem.file")
	mc := &api.Machine{ID: id, Name: "copia", PID: os.Getpid(), DiffBase: base}
	escribirPaginas(t, filepath.Join(dir, "mem.file"), nil, paginaDe('D'))
	ruta := m.materializarFull(context.Background(), mc, dir)
	enlace := m.fullDeCongelar(mc, dir, base)
	if enlace == "" {
		t.Fatal("el thaw no tomó la memoria hecha al congelar")
	}
	antes, err := os.Stat(ruta)
	if err != nil {
		t.Fatal(err)
	}
	m.apuntarMemoriaCargada(id, mc.PID, m.mirarMemoria(id, enlace))

	_ = os.Remove(filepath.Join(dir, "mem.file"))
	escribirPaginas(t, filepath.Join(dir, "mem.file"), paginaDe('E'), paginaDe('D'))
	previa := m.volcadoPrevio(mc, m.dir(id))
	if previa == nil {
		t.Fatal("no se apuntó lo que cargó el thaw")
	}
	defer previa.f.Close()
	otra := *previa
	otra.ruta = base
	if m.actualizarFull(context.Background(), mc, dir, &otra, []tramo{{0, pagina}}) != "" {
		t.Error("puso al día una memoria que no es la suya")
	}
	if got := m.actualizarFull(context.Background(), mc, dir, previa, []tramo{{0, pagina}}); got != ruta {
		t.Fatalf("no la puso al día: %q", got)
	}
	if fi, err := os.Stat(ruta); err != nil || !os.SameFile(fi, antes) {
		t.Error("se rehízo en vez de ponerse al día")
	}
	if got := leerPaginas(t, ruta, 2); !bytes.Equal(got[0], paginaDe('E')) || !bytes.Equal(got[1], paginaDe('D')) {
		t.Error("le falta lo escrito desde entonces")
	}
	if m.fullDeCongelar(mc, dir, base) == "" {
		t.Error("el thaw no la toma")
	}

	// A medias no queda sellada.
	ctx, cancelar := context.WithCancel(context.Background())
	cancelar()
	if m.actualizarFull(ctx, mc, dir, previa, []tramo{{0, pagina}}) != "" || m.fullDeCongelar(mc, dir, base) != "" {
		t.Error("una memoria a medias quedó sellada")
	}
}

// Tras reiniciar el host, la memoria hecha al congelar no vale aunque siga
// en disco: lo que no llegó a sincronizarse puede faltar. El thaw la rehace.
// Y si el freeze no puede hacerla, no deja ni memoria ni marca.
func TestFullHechoAlCongelarNoSobreviveAlReinicio(t *testing.T) {
	if _, err := os.Stat(rutaArranque); err != nil {
		t.Skip("sin boot_id")
	}
	m, _ := managerConAlmacen(t, "c0aa170000000024", "dorado")
	if _, err := m.Commit(context.Background(), "c0aa170000000024", "dorado", false); err != nil {
		t.Fatal(err)
	}
	m.sueltas.Wait()
	id := "0123456789abcdef"
	dir := filepath.Join(m.root, "machines", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !sabeDeHuecos(t, dir) {
		t.Skip("este sistema de ficheros no distingue huecos")
	}
	base := filepath.Join(m.snapDir("dorado"), "mem.file")
	mc := &api.Machine{ID: id, Name: "copia", MemMiB: 1, DiffBase: base}
	escribirPaginas(t, filepath.Join(dir, "mem.file"), nil, paginaDe('D'))

	if m.materializarFull(context.Background(), mc, dir) == "" {
		t.Fatal("el freeze no dejó hecha la memoria")
	}
	otro := filepath.Join(t.TempDir(), "boot_id")
	if err := os.WriteFile(otro, []byte("otro-arranque\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := rutaArranque
	rutaArranque = otro
	t.Cleanup(func() { rutaArranque = prev })
	if m.fullDeCongelar(mc, dir, base) != "" {
		t.Fatal("el thaw tomó una memoria hecha antes del reinicio")
	}
	full, err := m.prepararMemoriaDesdeDiff(context.Background(), mc, dir, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := leerPaginas(t, full, 2); !bytes.Equal(got[0], paginaDe('A')) || !bytes.Equal(got[1], paginaDe('D')) {
		t.Error("la memoria rehecha tras el reinicio no es base + diff")
	}

	// Sin la base no se puede hacer: ni memoria ni marca en el almacén. El
	// freeze retira antes la del despertar anterior (borrarMemoriaAlmacen).
	rutaArranque = prev
	m.borrarMemoriaAlmacen(id)
	mc.DiffBase = filepath.Join(t.TempDir(), "no-existe")
	if m.materializarFull(context.Background(), mc, dir) != "" {
		t.Fatal("materializarFull sin base devolvió una memoria")
	}
	for _, f := range []string{memFull, marcaFullListo} {
		if _, err := os.Lstat(filepath.Join(m.alm.dirInstancia(id), f)); !os.IsNotExist(err) {
			t.Errorf("queda %s de una memoria que no se pudo hacer (%v)", f, err)
		}
	}
}
