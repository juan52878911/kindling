package machine

import (
	"context"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/juan52878911/kindling/internal/fc"
)

const mapasEnFrio = `555559116000-555559118000 rw-p 00000000 00:00 0                          [heap]
74be6b400000-74be7b400000 rw-p 00000000 00:00 0 
74be7bae8000-74be7baf8000 rw-p 002e7000 07:00 1966086                    /firecracker
74be7bb28000-74be7bb2b000 rw-s 00000000 00:10 58                         anon_inode:kvm-vcpu:0
74be7bbbd000-74be7bbbe000 rw-s 00000000 00:01 13693390                   /memfd:iov_deque (deleted)
`

// procFalso deja en un /proc de mentira el VMM pid.
func procFalso(t *testing.T, pid int, swap, mapas string) {
	t.Helper()
	antes := procRaiz
	procRaiz = t.TempDir()
	t.Cleanup(func() { procRaiz = antes })
	dir := filepath.Join(procRaiz, strconv.Itoa(pid))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	escribirSwapFalso(t, pid, swap)
	if err := os.WriteFile(filepath.Join(dir, "maps"), []byte(mapas), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/jails/x/root/firecracker", filepath.Join(dir, "exe")); err != nil {
		t.Fatal(err)
	}
}

func escribirSwapFalso(t *testing.T, pid int, swap string) {
	t.Helper()
	dir := filepath.Join(procRaiz, strconv.Itoa(pid))
	if err := os.WriteFile(filepath.Join(dir, "status"), []byte("Name:\tfirecracker\nVmRSS:\t 900 kB\n"+swap+"Threads:\t3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	escribirSwapExactoFalso(t, pid, strings.TrimPrefix(swap, "Vm"))
}

func escribirSwapExactoFalso(t *testing.T, pid int, swap string) {
	t.Helper()
	p := filepath.Join(procRaiz, strconv.Itoa(pid), "smaps_rollup")
	if err := os.WriteFile(p, []byte("00400000-7ff000000000 ---p 00000000 00:00 0 [rollup]\nRss:  900 kB\n"+swap+"SwapPss:  0 kB\nLocked:  0 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRAMAnonimaSinSwap(t *testing.T) {
	const sinSwap = "VmSwap:\t       0 kB\n"
	for nombre, c := range map[string]struct {
		swap, mapas string
		quiere      bool
	}{
		"arrancada en frío": {sinSwap, mapasEnFrio, true},
		"con swap":          {"VmSwap:\t       4 kB\n", mapasEnFrio, false},
		"sin VmSwap":        {"", mapasEnFrio, false},
		"de un dorado":      {sinSwap, mapasEnFrio + "7c0648e00000-7c0648e02000 rw-p 00000000 00:63 259 /cow/m/a/mem.full\n", false},
		"en un memfd":       {sinSwap, mapasEnFrio + "7c0648e00000-7c0658e00000 rw-s 00000000 00:01 9 /memfd:guest_mem (deleted)\n", false},
		"línea rara":        {sinSwap, mapasEnFrio + "basura\n", false},
		"sin mapas":         {sinSwap, "", false},
	} {
		procFalso(t, 77, c.swap, c.mapas)
		if got := ramAnonimaSinSwap(77); got != c.quiere {
			t.Errorf("%s: %v, quería %v", nombre, got, c.quiere)
		}
	}
	// El contador de status es aproximado: manda smaps_rollup.
	for _, exacto := range []string{"Swap:\t 64 kB\n", ""} {
		procFalso(t, 77, sinSwap, mapasEnFrio)
		if err := os.Remove(filepath.Join(procRaiz, "77", "smaps_rollup")); err != nil {
			t.Fatal(err)
		}
		escribirSwapExactoFalso(t, 77, exacto)
		if ramAnonimaSinSwap(77) {
			t.Errorf("con %q en smaps_rollup la dio por residente", exacto)
		}
	}
	if ramAnonimaSinSwap(0) || ramAnonimaSinSwap(78) {
		t.Error("sin proceso no se sabe nada de su memoria")
	}
}

// Qué volcados se piden al VMM según cómo esté su memoria.
func TestVolcarEntera(t *testing.T) {
	if backendVMM != BackendFirecracker {
		t.Skip("solo Firecracker vuelca así")
	}
	const sinSwap, conSwap = "VmSwap:\t0 kB\n", "VmSwap:\t8 kB\n"
	for nombre, c := range map[string]struct {
		swap   string
		gancho func(*testing.T, *fcFalso)
		quiere string
	}{
		"solo lo residente":       {sinSwap, nil, "Diff"},
		"con swap, entera":        {conSwap, nil, "Full"},
		"al swap mientras vuelca": {sinSwap, func(t *testing.T, f *fcFalso) { f.enGancho(func(_, _ string) { escribirSwapFalso(t, 77, conSwap) }) }, "Diff Full"},
	} {
		t.Run(nombre, func(t *testing.T) {
			procFalso(t, 77, c.swap, mapasEnFrio)
			falso := nuevoFcFalso(t)
			if c.gancho != nil {
				c.gancho(t, falso)
			}
			if err := volcarEntera(context.Background(), fc.New(falso.Sock), 77, "/snap.file", "/mem.file"); err != nil {
				t.Fatal(err)
			}
			if got := tiposDeVolcado(falso); got != c.quiere {
				t.Fatalf("volcados %q, quería %q", got, c.quiere)
			}
		})
	}
}

// Lo que el invitado devolvió es memoria anónima en el sitio justo del
// fichero; cualquier otra cosa se da por viva.
func TestRAMDeSuFichero(t *testing.T) {
	const M = math.MaxInt64
	const de = " rw-p %s 00:63 259 /cow/m/a/mem.full\n"
	linea := func(rango, off string) string { return rango + strings.Replace(de, "%s", off, 1) }
	const anon = " rw-p 00000000 00:00 0\n"
	for nombre, c := range map[string]struct {
		mapas  string
		quiere []tramo
	}{
		"entero": {linea("10000000-20000000", "00000000"), []tramo{{0, M}}},
		"con un hueco devuelto": {
			linea("10000000-10400000", "00000000") + "10400000-10800000" + anon + linea("10800000-20000000", "00800000"),
			[]tramo{{0, 0x400000}, {0x800000, M}}},
		"hueco en dos trozos": {
			linea("10000000-10400000", "00000000") + "10400000-10600000" + anon + "10600000-10800000" + anon + linea("10800000-20000000", "00800000"),
			[]tramo{{0, 0x400000}, {0x800000, M}}},
		"hueco con un corte": {
			linea("10000000-10400000", "00000000") + "10400000-10500000" + anon + "10600000-10800000" + anon + linea("10800000-20000000", "00800000"),
			[]tramo{{0, 0x400000}, {0x400000, M}}},
		"otra región de la RAM": {
			linea("10000000-10400000", "00000000") + "10400000-10800000" + anon + linea("30000000-40000000", "00800000"),
			[]tramo{{0, 0x400000}, {0x400000, M}}},
		"el principio y el final no se saben": {
			"0ff00000-10000000" + anon + linea("10000000-10400000", "00100000") + "10400000-10800000" + anon,
			[]tramo{{0, M}}},
		"dos ficheros": {
			linea("10000000-10400000", "00000000") + "10800000-20000000 rw-p 00800000 00:63 777 /otro\n",
			[]tramo{{0, M}}},
		"ilegible": {linea("10000000-10400000", "zz"), []tramo{{0, M}}},
		"anónima":  {mapasEnFrio, []tramo{{0, M}}},
	} {
		procFalso(t, 77, "VmSwap:\t0 kB\n", c.mapas)
		if got := ramDeSuFichero(77); !slices.Equal(got, c.quiere) {
			t.Errorf("%s: %x, quería %x", nombre, got, c.quiere)
		}
	}
	if got := ramDeSuFichero(78); !slices.Equal(got, []tramo{{0, M}}) {
		t.Errorf("sin proceso: %x", got)
	}
}

// tiposDeVolcado son los volcados que se le pidieron al VMM, en orden.
func tiposDeVolcado(falso *fcFalso) string {
	var tipos []string
	for _, ll := range falso.llamadasA(http.MethodPut, "/snapshot/create") {
		for _, tipo := range []string{"Diff", "Full"} {
			if strings.Contains(string(ll.Cuerpo), `"`+tipo+`"`) {
				tipos = append(tipos, tipo)
			}
		}
	}
	return strings.Join(tipos, " ")
}
