package machine

import (
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

// El proceso pierde las páginas de su ejecutable y sigue funcionando.
func TestSoltarBinarioVMM(t *testing.T) {
	yo, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Una copia, como la de jailer: si la comparte otro proceso, el kernel no
	// la suelta. Hijo de este mismo test, que espera en ayudanteEco.
	b, err := os.ReadFile(yo)
	if err != nil {
		t.Fatal(err)
	}
	copia := t.TempDir() + "/vmm"
	if err := os.WriteFile(copia, b, 0o700); err != nil {
		t.Fatal(err)
	}
	// Al disco ya: el kernel no suelta páginas sucias, y puede tardar 30 s en
	// escribirlas por su cuenta.
	if f, err := os.Open(copia); err != nil {
		t.Fatal(err)
	} else if err := errors.Join(f.Sync(), f.Close()); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(copia, "-test.run=^TestAyudanteEco$")
	cmd.Env = append(os.Environ(), "KT_AYUDANTE_ECO=1")
	in, _ := cmd.StdinPipe()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { in.Close(); _ = cmd.Wait() }()
	eco := func() {
		t.Helper()
		buf := make([]byte, 8)
		if _, err := in.Write([]byte("hola")); err != nil {
			t.Fatal(err)
		}
		if n, err := out.Read(buf); err != nil || string(buf[:n]) != "hola" {
			t.Fatalf("el proceso no contesta: %q %v", buf[:n], err)
		}
	}
	eco()
	exe := func() (kib int) {
		s, err := os.ReadFile("/proc/" + strconv.Itoa(cmd.Process.Pid) + "/smaps")
		if err != nil {
			t.Fatal(err)
		}
		suyo := false
		for l := range strings.Lines(string(s)) {
			f := strings.Fields(l)
			if !strings.HasSuffix(f[0], ":") {
				suyo = strings.Contains(l, copia)
			} else if suyo && f[0] == "Rss:" {
				n, _ := strconv.Atoi(f[1])
				kib += n
			}
		}
		return kib
	}
	antes := exe()
	for plazo := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if err := soltarBinarioVMM(cmd.Process.Pid); err != nil {
			t.Skipf("este kernel no deja: %v", err)
		}
		if exe() < antes/2 {
			break
		}
		if time.Now().After(plazo) {
			t.Fatalf("de %d KiB quedan %d", antes, exe())
		}
	}
	eco()
	if err := soltarBinarioVMM(1 << 30); err == nil {
		t.Error("un PID que no existe no da error")
	}
}

func TestAyudanteEco(t *testing.T) {
	if os.Getenv("KT_AYUDANTE_ECO") == "" {
		t.Skip("solo lo lanza TestSoltarBinarioVMM")
	}
	buf := make([]byte, 8)
	for {
		n, err := os.Stdin.Read(buf)
		if err != nil {
			os.Exit(0)
		}
		os.Stdout.Write(buf[:n])
	}
}

func TestMapasDe(t *testing.T) {
	got := mapasDe("1000-3000 r-xp 00000000 00:21 77 /firecracker\n"+
		"3000-4000 rw-p 00002000 00:21 77 /firecracker\n"+
		"5000-6000 r--p 00000000 00:21 78 /otro\n"+
		"7000-8000 rw-p 00000000 00:00 0 \n", 77)
	if len(got) != 1 || got[0] != (iovec{0x1000, 0x2000}) {
		t.Errorf("mapasDe = %v", got)
	}
}
