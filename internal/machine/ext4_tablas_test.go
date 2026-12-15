package machine

import (
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
	"time"

	"github.com/juan52878911/kindling/internal/ext4"
)

func necesitaMkfs(t *testing.T) {
	t.Helper()
	if buscarE2fs("mkfs.ext4") == "" && buscarE2fs("mke2fs") == "" {
		t.Skip("sin e2fsprogs (mkfs.ext4)")
	}
}

// mkfsEn formatea un fichero recién truncado con las opciones -E dadas.
func mkfsEn(t *testing.T, path string, mib int64, extendidas string, extra ...string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, mib<<20); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-q", "-F", "-E", extendidas}, extra...)
	if out, err := e2fsCmd(context.Background(), "mkfs.ext4", append(args, path)...).CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v: %s", err, out)
	}
}

func asignado(t *testing.T, path string) int64 {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Sys().(*syscall.Stat_t).Blocks * 512
}

func TestTablasSinCerarDistingueElFormato(t *testing.T) {
	necesitaMkfs(t)
	dir := t.TempDir()
	viejo := filepath.Join(dir, "viejo.ext4")
	mkfsEn(t, viejo, 256, "nodiscard", "-O", "^has_journal")
	if sin, err := tablasSinCerar(viejo); err != nil || !sin {
		t.Fatalf("formato de antes (-E nodiscard): sinCerar=%v err=%v, quería true", sin, err)
	}
	if runtime.GOOS != "linux" {
		return // mke2fs solo perfora (y marca las tablas) donde hay fallocate
	}
	nuevo := filepath.Join(dir, "nuevo.ext4")
	mkfsEn(t, nuevo, 256, opcionesMkfsNuevo, "-O", "^has_journal")
	if sin, err := tablasSinCerar(nuevo); err != nil || sin {
		t.Fatalf("formato nuevo: sinCerar=%v err=%v, quería false", sin, err)
	}
}

func TestTablasSinCerarExt4Propio(t *testing.T) {
	// Lo que escribe internal/ext4 (la plantilla de kling up en el Mac) no
	// tiene sumas de grupo: el kernel no inicializa nada en diferido.
	path := filepath.Join(t.TempDir(), "propio.ext4")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ext4.Write(f, ext4.NewDir(0o755, 0, 0, time.Now()), nil, ext4.Options{
		LostFound: true, MinBlocks: 64 << 20 / ext4.BlockSize, InodeRatio: 16384, ZeroHoles: true,
	})
	f.Close()
	if err != nil {
		t.Fatal(err)
	}
	if sin, err := tablasSinCerar(path); err != nil || sin {
		t.Fatalf("sinCerar=%v err=%v, quería false", sin, err)
	}
}

func TestTablasSinCerarRechazaLoQueNoEsUnExt4(t *testing.T) {
	dir := t.TempDir()
	ceros := filepath.Join(dir, "ceros")
	if err := os.WriteFile(ceros, make([]byte, 8192), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tablasSinCerar(ceros); err == nil {
		t.Fatal("un fichero de ceros pasó por ext4")
	}
	corto := filepath.Join(dir, "corto")
	if err := os.WriteFile(corto, make([]byte, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tablasSinCerar(corto); err == nil {
		t.Fatal("un fichero sin superbloque no dio error")
	}

	// Superbloque que dice tener sumas de grupo y más grupos de los que caben:
	// error, no un sí o un no inventados.
	sb := make([]byte, 4096)
	le := binary.LittleEndian
	le.PutUint16(sb[ext4SuperOff+0x38:], ext4Magic)
	le.PutUint32(sb[ext4SuperOff+0x64:], ext4RoCompatMetaCs)
	le.PutUint32(sb[ext4SuperOff+0x04:], 1<<30)
	le.PutUint32(sb[ext4SuperOff+0x20:], 8)
	le.PutUint32(sb[ext4SuperOff+0x18:], 2)
	mentiroso := filepath.Join(dir, "mentiroso")
	if err := os.WriteFile(mentiroso, sb, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tablasSinCerar(mentiroso); err == nil {
		t.Fatal("un superbloque con 2^27 grupos no dio error")
	}
	// Grupos razonables pero la tabla de descriptores no está en el fichero.
	le.PutUint32(sb[ext4SuperOff+0x04:], 32768*4)
	le.PutUint32(sb[ext4SuperOff+0x20:], 32768)
	if err := os.WriteFile(mentiroso, sb, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := tablasSinCerar(mentiroso); err == nil {
		t.Fatal("una tabla de descriptores cortada no dio error")
	}

	enlace := filepath.Join(dir, "enlace")
	if err := os.Symlink(ceros, enlace); err != nil {
		t.Fatal(err)
	}
	if _, err := tablasSinCerar(enlace); err == nil {
		t.Fatal("siguió un enlace simbólico")
	}
}

func TestPlantillaOverlayViejaSeRehace(t *testing.T) {
	necesitaMkfs(t)
	if runtime.GOOS != "linux" {
		t.Skip("mke2fs solo marca las tablas a cero donde puede perforar")
	}
	m := newTestManager(t)
	ruta := m.overlayTemplatePath()
	if err := os.MkdirAll(filepath.Dir(ruta), 0o755); err != nil {
		t.Fatal(err)
	}
	mkfsEn(t, ruta, defaultOverlayMiB, "nodiscard", "-O", "^has_journal")
	var antes syscall.Stat_t
	if err := syscall.Stat(ruta, &antes); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureOverlayTemplate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var despues syscall.Stat_t
	if err := syscall.Stat(ruta, &despues); err != nil {
		t.Fatal(err)
	}
	if despues.Ino == antes.Ino {
		t.Fatal("la plantilla vieja no se rehízo")
	}
	if sin, err := tablasSinCerar(ruta); err != nil || sin {
		t.Fatalf("plantilla rehecha: sinCerar=%v err=%v", sin, err)
	}
	if out, err := e2fsCmd(context.Background(), "e2fsck", "-fn", ruta).CombinedOutput(); err != nil {
		t.Fatalf("e2fsck de la plantilla: %v: %s", err, out)
	}
	if a := asignado(t, ruta); a > 1<<20 {
		t.Fatalf("la plantilla ocupa %d bytes en disco, quería menos de 1 MiB", a)
	}
	// Ya revisada: otra llamada no la toca.
	if err := m.ensureOverlayTemplate(context.Background()); err != nil {
		t.Fatal(err)
	}
	var otra syscall.Stat_t
	if err := syscall.Stat(ruta, &otra); err != nil {
		t.Fatal(err)
	}
	if otra.Ino != despues.Ino {
		t.Fatal("la plantilla buena se rehízo otra vez")
	}
}

func TestPlantillaOverlayIlegibleSeQueda(t *testing.T) {
	// Si no se puede leer el formato, la plantilla se deja como está: no es
	// motivo para dejar de arrancar máquinas.
	m := newTestManager(t)
	ruta := m.overlayTemplatePath()
	if err := os.MkdirAll(filepath.Dir(ruta), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ruta, []byte("no es un ext4"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.ensureOverlayTemplate(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(ruta)
	if err != nil || string(b) != "no es un ext4" {
		t.Fatalf("la plantilla cambió: %q %v", b, err)
	}
}

func TestVolumenNuevoNoReservaTablasNiJournal(t *testing.T) {
	necesitaMkfs(t)
	if runtime.GOOS != "linux" {
		t.Skip("mke2fs solo marca las tablas a cero donde puede perforar")
	}
	path := filepath.Join(t.TempDir(), "vol.ext4")
	if err := createVolumeImage(context.Background(), path, 1024); err != nil {
		t.Fatal(err)
	}
	if sin, err := tablasSinCerar(path); err != nil || sin {
		t.Fatalf("volumen nuevo: sinCerar=%v err=%v", sin, err)
	}
	if out, err := e2fsCmd(context.Background(), "e2fsck", "-fn", path).CombinedOutput(); err != nil {
		t.Fatalf("e2fsck del volumen: %v: %s", err, out)
	}
	// Antes: 33 MiB (journal de 32 puesto a cero con ZERO_RANGE) y 16 más que
	// escribía el invitado al montar.
	if a := asignado(t, path); a > 2<<20 {
		t.Fatalf("un volumen de 1 GiB recién hecho ocupa %d bytes", a)
	}
}
