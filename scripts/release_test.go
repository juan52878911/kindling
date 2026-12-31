package scripts

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// release.sh es la puerta de cada release: estos tests lo corren con
// --dry-run sobre un repo de usar y tirar, con un origin local y un gh falso
// que contesta las check runs y los commit status desde ficheros (y aplica el
// --jq con el jq del sistema, como haría gh). Comprueban que la puerta se
// cierra de verdad: sin el e2e de kling-hv, con un job obligatorio saltado o
// con entradas en [Unreleased], -n sale con error aunque enseñe las notas.

const changelogListo = `# Changelog

## [Unreleased]

## [1.0.0] - 2026-11-10

### Added

- Something.

[Unreleased]: https://example.invalid/compare/v1.0.0...HEAD
`

// Los jobs de ci.yml tal como los nombra GitHub en un push a main.
var jobsCI = []string{
	"make test cross (.)", "make test cross (ext/db)", "make test cross (ext/mcp)",
	"make test cross (ext/phone)", "make test cross (ext/sandbox)",
	"núcleo sin dependencias ni cgo", "kling-unpack (Rust)", "go.work",
	"clon real (xfs)", "clon real (btrfs)", "kling-vz and kling-hv (macOS)",
	"clon real (apfs)", "lint (govulncheck, staticcheck, shellcheck, apidiff)",
	"operator image (docker build)",
}

type checkRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
}

func runsVerdes(extra ...checkRun) []checkRun {
	var r []checkRun
	for _, n := range jobsCI {
		r = append(r, checkRun{n, "completed", "success"})
	}
	return append(r, extra...)
}

type escenario struct {
	runs      []checkRun
	statusHV  string // "" sin commit status e2e-mac/kling-hv
	changelog string
	env       []string
	readme    string // el README.md del repo; vacío, uno sin pin de versión
	version   string // la etiqueta que se pide; vacía, v1.0.0
}

// correrRelease monta el repo, corre release.sh -n v1.0.0 y devuelve la
// salida combinada y si salió con 0.
func correrRelease(t *testing.T, e escenario) (string, bool) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("sin jq: el gh falso lo necesita para el --jq")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("sin git")
	}
	raiz := t.TempDir()
	repo := filepath.Join(raiz, "repo")
	origin := filepath.Join(raiz, "origin.git")
	falsos := filepath.Join(raiz, "bin")
	datos := filepath.Join(raiz, "datos")
	for _, d := range []string{filepath.Join(repo, "scripts"), falsos, datos} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"release.sh", "release-notes.sh", "e2e-hv-estado.sh"} {
		b, err := os.ReadFile(f)
		if os.IsNotExist(err) && f == "e2e-hv-estado.sh" {
			continue // sin él, release.sh no encuentra el estado y bloquea
		}
		if err != nil {
			t.Fatal(err)
		}
		escribir(t, filepath.Join(repo, "scripts", f), string(b), 0o755)
	}
	escribir(t, filepath.Join(repo, "scripts", "install.sh"), "KLING_RELEASE_PUBKEYS=\"clave\"\n", 0o755)
	cl := e.changelog
	if cl == "" {
		cl = changelogListo
	}
	escribir(t, filepath.Join(repo, "CHANGELOG.md"), cl, 0o644)
	rd := e.readme
	if rd == "" {
		rd = "# kindling\n\n## Install\n\n```sh\ncurl -fsSL https://example.invalid/install.sh | sudo sh\n```\n"
	}
	escribir(t, filepath.Join(repo, "README.md"), rd, 0o644)

	// go falso: `firmar check` no es lo que se prueba aquí.
	escribir(t, filepath.Join(falsos, "go"), "#!/bin/sh\nexit 0\n", 0o755)
	// gh falso: gh api URL [--jq FILTRO], con las respuestas en $DATOS.
	escribir(t, filepath.Join(falsos, "gh"), `#!/bin/sh
[ "$1" = api ] || exit 1
url=$2; shift 2
case "$url" in
  *check-runs*) f="$DATOS/check-runs.json" ;;
  */status)     f="$DATOS/status.json" ;;
  *) exit 1 ;;
esac
if [ "${1:-}" = --jq ]; then exec jq -r "$2" "$f"; fi
cat "$f"
`, 0o755)
	runs, _ := json.Marshal(map[string]any{"check_runs": e.runs})
	escribir(t, filepath.Join(datos, "check-runs.json"), string(runs), 0o644)
	var st []map[string]string
	if e.statusHV != "" {
		st = append(st, map[string]string{"context": "e2e-mac/kling-hv", "state": e.statusHV})
	}
	stj, _ := json.Marshal(map[string]any{"statuses": st})
	escribir(t, filepath.Join(datos, "status.json"), string(stj), 0o644)

	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git(raiz, "init", "-q", "--bare", "-b", "main", origin)
	git(repo, "init", "-q", "-b", "main")
	git(repo, "add", ".")
	git(repo, "commit", "-q", "-m", "x")
	git(repo, "remote", "add", "origin", origin)
	git(repo, "push", "-q", "origin", "main")

	version := e.version
	if version == "" {
		version = "v1.0.0"
	}
	cmd := exec.Command("sh", "scripts/release.sh", "-n", version)
	cmd.Dir = repo
	cmd.Env = append(os.Environ(), "PATH="+falsos+string(os.PathListSeparator)+os.Getenv("PATH"),
		"DATOS="+datos, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "KLING_E2E_HV=", "VERSION=")
	sha, err := exec.Command("git", "-C", repo, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range e.env {
		cmd.Env = append(cmd.Env, strings.ReplaceAll(v, "@SHA@", strings.TrimSpace(string(sha))))
	}
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func escribir(t *testing.T, path, s string, modo os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), modo); err != nil {
		t.Fatal(err)
	}
}

func TestReleaseDryRunPasaConTodoVerde(t *testing.T) {
	out, ok := correrRelease(t, escenario{
		// Lo que no es obligatorio puede saltarse (el e2e de Linux sin KVM).
		runs:     runsVerdes(checkRun{"microVMs (Firecracker, KVM)", "completed", "skipped"}),
		statusHV: "success",
	})
	if !ok {
		t.Fatalf("release.sh -n falló con todo en verde:\n%s", out)
	}
	if !strings.Contains(out, "Something.") {
		t.Errorf("las notas no salen en el dry-run:\n%s", out)
	}
}

// Sin el commit status del e2e de kling-hv no hay release 1.x, y la línea a
// mano (KLING_E2E_HV) ya no lo sustituye: era un prefijo del sha que nadie
// comprobaba que se hubiese corrido.
func TestReleaseSinE2EHVFallaAunqueHayaKLING_E2E_HV(t *testing.T) {
	for _, env := range [][]string{nil, {"KLING_E2E_HV=0000000"}} {
		e := escenario{runs: runsVerdes(), env: env}
		out, ok := correrRelease(t, e)
		if ok {
			t.Fatalf("release.sh -n %v sin status e2e-mac/kling-hv salió con 0:\n%s", env, out)
		}
		if !strings.Contains(out, "kling-hv e2e not run") {
			t.Errorf("%v: no dice qué falta:\n%s", env, out)
		}
	}
	// KLING_E2E_HV con el sha de verdad tampoco vale.
	out, ok := correrRelease(t, escenario{runs: runsVerdes(), env: []string{"KLING_E2E_HV=@SHA@"}})
	if ok {
		t.Fatalf("KLING_E2E_HV sigue abriendo la puerta:\n%s", out)
	}
	// Un status en failure tampoco.
	if out, ok := correrRelease(t, escenario{runs: runsVerdes(), statusHV: "failure"}); ok {
		t.Fatalf("status en failure aceptado:\n%s", out)
	}
}

func TestReleaseJobObligatorioSaltadoNoEsVerde(t *testing.T) {
	runs := runsVerdes()
	for i := range runs {
		if strings.HasPrefix(runs[i].Name, "lint") {
			runs[i].Conclusion = "skipped"
		}
	}
	out, ok := correrRelease(t, escenario{runs: runs, statusHV: "success"})
	if ok || !strings.Contains(out, "lint") {
		t.Fatalf("un lint saltado contó como verde (ok=%v):\n%s", ok, out)
	}
	// Y uno que ni aparece (se borró del workflow o no llegó a correr).
	out, ok = correrRelease(t, escenario{runs: runsVerdes()[1:], statusHV: "success"})
	if ok {
		t.Fatalf("sin \"make test cross (.)\" la puerta se abrió:\n%s", out)
	}
	runs = nil
	for _, r := range runsVerdes() {
		if !strings.HasPrefix(r.Name, "lint") {
			runs = append(runs, r)
		}
	}
	out, ok = correrRelease(t, escenario{runs: runs, statusHV: "success"})
	if ok || !strings.Contains(out, "lint") {
		t.Fatalf("sin lint la puerta se abrió (ok=%v):\n%s", ok, out)
	}
}

// Una etiqueta lleva todo lo de main: lo que siga en [Unreleased] saldría en
// el binario y no en sus notas.
func TestReleaseSeNiegaConUnreleasedNoVacio(t *testing.T) {
	cl := strings.Replace(changelogListo, "## [Unreleased]\n", "## [Unreleased]\n\n### Fixed\n\n- Pending.\n", 1)
	out, ok := correrRelease(t, escenario{runs: runsVerdes(), statusHV: "success", changelog: cl})
	if ok || !strings.Contains(out, "[Unreleased]") {
		t.Fatalf("[Unreleased] con entradas no paró la release (ok=%v):\n%s", ok, out)
	}
}

// La lista de jobs obligatorios de release.sh y los jobs de ci.yml no pueden
// separarse: un job nuevo que nadie añada a la lista podría saltarse sin que
// la puerta lo note, y uno que ya no existe la cerraría para siempre. Los
// nombres con ${{ matrix.K }} se expanden con la lista en línea `K: [a, b]`
// de su job.
func TestReleaseObligatoriosSonLosJobsDeCI(t *testing.T) {
	ci, err := os.ReadFile("../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	rel, err := os.ReadFile("release.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`CI_OBLIGATORIOS='([^']*)'`).FindSubmatch(rel)
	if m == nil {
		t.Fatal("release.sh sin CI_OBLIGATORIOS")
	}
	obl := map[string]bool{}
	for _, n := range strings.Split(string(m[1]), "\n") {
		obl[n] = true
	}

	i := strings.Index(string(ci), "\njobs:\n")
	if i < 0 {
		t.Fatal("ci.yml sin jobs:")
	}
	nombreRe := regexp.MustCompile(`(?m)^    name: (.+)$`)
	matrizRe := regexp.MustCompile(`\$\{\{ matrix\.(\w+) \}\}`)
	var deCI []string
	// Un bloque por job: las claves de dos espacios bajo jobs:.
	for _, bloque := range regexp.MustCompile(`(?m)^  [\w-]+:$`).Split(string(ci[i:]), -1)[1:] {
		nm := nombreRe.FindStringSubmatch(bloque)
		if nm == nil {
			t.Fatalf("job sin name: en ci.yml:\n%.200s", bloque)
		}
		nombre := nm[1]
		k := matrizRe.FindStringSubmatch(nombre)
		if k == nil {
			deCI = append(deCI, nombre)
			continue
		}
		vals := regexp.MustCompile(`(?m)^        ` + k[1] + `: \[(.*)\]$`).FindStringSubmatch(bloque)
		if vals == nil {
			t.Fatalf("%q: sin la lista en línea de matrix.%s", nombre, k[1])
		}
		for _, v := range strings.Split(vals[1], ",") {
			deCI = append(deCI, strings.Replace(nombre, k[0], strings.TrimSpace(v), 1))
		}
	}
	for _, n := range deCI {
		if !obl[n] {
			t.Errorf("el job %q de ci.yml no está en CI_OBLIGATORIOS de release.sh", n)
		}
		delete(obl, n)
	}
	for n := range obl {
		t.Errorf("CI_OBLIGATORIOS tiene %q, que ci.yml ya no corre", n)
	}
	// Y el gh falso de estos tests contesta con los mismos.
	if strings.Join(deCI, "|") != strings.Join(jobsCI, "|") {
		t.Errorf("jobsCI del test se ha separado de ci.yml:\n ci.yml %q\n test   %q", deCI, jobsCI)
	}
}

// El job del e2e del Mac (e2e-mac.yml), tal como sale en las check runs.
const e2eMacJob = "microVMs (kling-hv, Hypervisor.framework)"

// Sin runner del Mac, e2e-mac.yml deja el e2e de kling-hv saltado y su aviso
// (sin-runner) en verde: ninguno de los dos abre la puerta de una 1.x. Y el
// job en success tampoco: con parts=upgrade sale verde sin haber corrido 92.
// Solo cuenta el commit status e2e-mac/kling-hv, que el job publica cuando
// corrieron y pasaron los dos.
func TestReleaseE2EMacSoloCuentaElStatus(t *testing.T) {
	out, ok := correrRelease(t, escenario{runs: runsVerdes(
		checkRun{e2eMacJob, "completed", "skipped"},
		checkRun{"microVMs (kling-hv) not run", "completed", "success"},
	)})
	if ok {
		t.Fatalf("el e2e del Mac saltado contó como hecho:\n%s", out)
	}
	if !strings.Contains(out, "kling-hv e2e not run") {
		t.Errorf("no dice qué falta:\n%s", out)
	}
	if out, ok := correrRelease(t, escenario{runs: runsVerdes(checkRun{e2eMacJob, "completed", "success"})}); ok {
		t.Fatalf("el job del Mac en verde sin commit status abrió la puerta:\n%s", out)
	}
	if out, ok := correrRelease(t, escenario{runs: runsVerdes(checkRun{e2eMacJob, "completed", "success"}), statusHV: "success"}); !ok {
		t.Fatalf("el commit status en success no abrió la puerta:\n%s", out)
	}
}

// pasosDeJob parte un job en sus pasos (los «- » con seis espacios).
func pasosDeJob(job string) []string { return strings.Split(job, "\n      - ") }

// idDePaso: el id: de un paso, o "".
func idDePaso(p string) string {
	m := regexp.MustCompile(`(?m)^\s+id:\s*(\S+)\s*$`).FindStringSubmatch(p)
	if m == nil {
		return ""
	}
	return m[1]
}

// El job e2e de e2e-mac.yml publica el commit status que mira release.sh (y
// el job release de release.yml), con el mismo contexto, y en success solo si
// los pasos de 92 y 95 corrieron y pasaron: un paso saltado no es un success.
func TestE2EMacWorkflowPublicaElStatus(t *testing.T) {
	est, err := os.ReadFile("e2e-hv-estado.sh")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?m)^CONTEXTO="([^"]+)"`).FindStringSubmatch(string(est))
	if m == nil {
		t.Fatal("e2e-hv-estado.sh sin CONTEXTO=")
	}
	contexto := m[1]
	rel, err := os.ReadFile("e2e-mac-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rel), `CONTEXTO="`+contexto+`"`) {
		t.Errorf("e2e-mac-release.sh no publica el contexto %q", contexto)
	}
	jobs := jobsDeWorkflow(t, "../.github/workflows/e2e-mac.yml")
	e2e, ok := jobs["e2e"]
	if !ok {
		t.Fatal("e2e-mac.yml sin job e2e")
	}
	if !regexp.MustCompile(`(?m)^      statuses:\s*write\s*$`).MatchString(e2e) {
		t.Error("job e2e de e2e-mac.yml sin permissions statuses: write")
	}
	var id92, id95, publica string
	for _, p := range pasosDeJob(e2e) {
		switch {
		case strings.Contains(p, "bash scripts/92-e2e-mac.sh"):
			id92 = idDePaso(p)
		case strings.Contains(p, "bash scripts/95-e2e-upgrade-mac.sh"):
			id95 = idDePaso(p)
		case strings.Contains(p, "/statuses/"):
			publica = p
		}
	}
	if id92 == "" || id95 == "" {
		t.Fatalf("los pasos de 92 y 95 sin id (92 %q, 95 %q)", id92, id95)
	}
	if publica == "" {
		t.Fatal("job e2e de e2e-mac.yml: ningún paso publica el commit status")
	}
	if !strings.Contains(publica, contexto) {
		t.Errorf("el paso que publica no usa el contexto %q:\n%s", contexto, publica)
	}
	for _, id := range []string{id92, id95} {
		if !strings.Contains(publica, "steps."+id+".outcome == 'success'") {
			t.Errorf("el paso que publica no exige steps.%s.outcome == 'success':\n%s", id, publica)
		}
	}
}

// correrVeredicto corre el tramo de e2e-mac-release.sh que va de las pruebas
// al final (marcas por commit y commit status), con 92 y 95 falsos que salen
// con r92 y r95 y un gh falso que apunta cada llamada. Las marcas de previas
// existen antes de empezar. Devuelve la salida, si salió con 0, lo que recibió
// gh y el directorio de las marcas.
func correrVeredicto(t *testing.T, r92, r95 int, previas ...string) (string, bool, string, string) {
	t.Helper()
	b, err := os.ReadFile("e2e-mac-release.sh")
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(b), "\n# ── las pruebas")
	if i < 0 {
		t.Fatal("e2e-mac-release.sh sin el tramo «las pruebas»")
	}
	raiz := t.TempDir()
	here := filepath.Join(raiz, "scripts")
	falsos := filepath.Join(raiz, "bin")
	cache := filepath.Join(raiz, "cache")
	hecho := filepath.Join(cache, "passed")
	for _, d := range []string{here, falsos, hecho, filepath.Join(raiz, "work")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const sha = "0123456789ab"
	for _, p := range previas {
		escribir(t, filepath.Join(hecho, sha+"."+p), "", 0o644)
	}
	escribir(t, filepath.Join(here, "92-e2e-mac.sh"), "exit "+strconv.Itoa(r92)+"\n", 0o755)
	escribir(t, filepath.Join(here, "95-e2e-upgrade-mac.sh"), "exit "+strconv.Itoa(r95)+"\n", 0o755)
	llamadas := filepath.Join(raiz, "gh.log")
	escribir(t, filepath.Join(falsos, "gh"), "#!/bin/sh\necho \"$*\" >> \""+llamadas+"\"\n", 0o755)
	// rev-parse HEAD del commit entero.
	escribir(t, filepath.Join(falsos, "git"), "#!/bin/sh\necho "+sha+"cdef0123456789abcdef0123456789\n", 0o755)
	preludio := `set -uo pipefail
HERE=` + here + `; TOP=` + raiz + `; E2E="92 95"; KLING_E2E_CACHE=` + cache + `
WORK=` + filepath.Join(raiz, "work") + `; BIN=$WORK/bin; IMGS=$WORK/images
SHA=` + sha + `; SUCIO=""; AGENTE=0; LABEL=dev.kindling.daemon
VMLINUX_SHA=aaaaaaaaaaaa; MIN_SHA=bbbbbbbbbbbb; OLD_TAG=v9.9.9; OLD_TAG_NOTA=""
say() { :; }; explica_agente() { :; }
`
	escribir(t, filepath.Join(raiz, "veredicto.sh"), preludio+string(b[i:]), 0o755)
	cmd := exec.Command("bash", filepath.Join(raiz, "veredicto.sh"))
	cmd.Env = append(os.Environ(), "PATH="+falsos+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+raiz, "KLING_E2E_STATUS=1")
	out, err := cmd.CombinedOutput()
	gh, _ := os.ReadFile(llamadas)
	return string(out), err == nil, string(gh), hecho
}

// Las marcas de una pasada anterior sobre el mismo commit no tapan un 92 que
// ahora falla: el commit no recibe success, recibe failure, y la marca de 92
// desaparece.
func TestE2EMacReleaseFalloConMarcasPreviasNoPublicaSuccess(t *testing.T) {
	out, ok, gh, hecho := correrVeredicto(t, 1, 0, "92", "95")
	if ok {
		t.Errorf("salió con 0 con 92 fallado:\n%s", out)
	}
	if strings.Contains(gh, "state=success") {
		t.Fatalf("publicó success con 92 fallado:\n%s\n%s", gh, out)
	}
	if !strings.Contains(gh, "state=failure") {
		t.Errorf("no publicó failure con 92 fallado:\n%s\n%s", gh, out)
	}
	if _, err := os.Stat(filepath.Join(hecho, "0123456789ab.92")); err == nil {
		t.Error("la marca de 92 sigue ahí tras un 92 fallado")
	}
}

// Y con las dos en verde, success.
func TestE2EMacReleaseDosVerdesPublicaSuccess(t *testing.T) {
	out, ok, gh, _ := correrVeredicto(t, 0, 0)
	if !ok || !strings.Contains(gh, "state=success") || strings.Contains(gh, "state=failure") {
		t.Fatalf("92 y 95 en verde: ok=%v gh=%q\n%s", ok, gh, out)
	}
}

// Un workflow_dispatch cuyo parts no nombra ninguna prueba falla en vez de
// dejar el job en verde sin haber corrido nada.
func TestE2EMacWorkflowPartsSinPruebasFalla(t *testing.T) {
	wf, err := os.ReadFile("../.github/workflows/e2e-mac.yml")
	if err != nil {
		t.Fatal(err)
	}
	s := string(wf)
	i := strings.Index(s, "\n      - name: parts\n")
	if i < 0 {
		t.Fatal("e2e-mac.yml sin el paso parts")
	}
	const run = "        run: |\n"
	j := strings.Index(s[i:], run)
	if j < 0 {
		t.Fatal("el paso parts sin run: |")
	}
	var guion []string
	for _, l := range strings.Split(s[i+j+len(run):], "\n") {
		if !strings.HasPrefix(l, "          ") {
			break
		}
		guion = append(guion, strings.TrimPrefix(l, "          "))
	}
	for parts, quiere := range map[string]bool{
		"e2e upgrade": true, "e2e": true, "upgrade": true, "nada": false, "92 95": false,
	} {
		cmd := exec.Command("bash", "-c", strings.Join(guion, "\n"))
		cmd.Env = append(os.Environ(), "PARTS="+parts)
		out, err := cmd.CombinedOutput()
		if (err == nil) != quiere {
			t.Errorf("parts %q: pasa=%v, se esperaba %v\n%s", parts, err == nil, quiere, out)
		}
	}
	// Los pasos 92 y 95 usan el mismo valor por defecto que el paso parts.
	if strings.Count(s, "inputs.parts || 'e2e upgrade'") != 3 {
		t.Error("el valor por defecto de parts no es el mismo en el paso parts y en 92/95")
	}
}

// release.sh se niega a etiquetar vX si el README fija otra versión, y una
// estable (que pasa a ser «latest») no puede dejar ningún pin.
func TestReleaseSeNiegaConElPinDelREADMEDistinto(t *testing.T) {
	pin := func(v string) string {
		return "# kindling\n\n## Install\n\n```sh\ncurl -fsSL https://example.invalid/install.sh | sudo sh -s -- --tag " + v + "\n```\n"
	}
	for _, c := range []struct {
		nombre, version, readme string
		ok                      bool
	}{
		{"prerelease con otro pin", "v1.0.0-rc.3", pin("v1.0.0-rc.2"), false},
		{"prerelease con su pin", "v1.0.0-rc.3", pin("v1.0.0-rc.3"), true},
		{"estable que sigue fijando", "v1.0.0", pin("v1.0.0-rc.3"), false},
		{"estable sin pin", "v1.0.0", "", true},
		{"estable con el ejemplo de la prosa", "v1.0.0", "Takes `--tag vX.Y.Z` and `--prefix DIR`.\n", true},
		{"prerelease con otro pin y el ejemplo", "v1.0.0-rc.3", pin("v1.0.0-rc.2") + "Takes `--tag vX.Y.Z`.\n", false},
	} {
		t.Run(c.nombre, func(t *testing.T) {
			cl := strings.Replace(changelogListo, "## [1.0.0] -", "## ["+strings.TrimPrefix(c.version, "v")+"] -", 1)
			out, ok := correrRelease(t, escenario{runs: runsVerdes(), statusHV: "success", readme: c.readme, version: c.version, changelog: cl})
			if ok != c.ok {
				t.Fatalf("ok=%v, quería %v:\n%s", ok, c.ok, out)
			}
			if !c.ok && !strings.Contains(out, "README") {
				t.Errorf("el rechazo no nombra el README:\n%s", out)
			}
		})
	}
}

// H-18: el commit status dice con qué kernel y qué min se ganó (sus sha256
// cortos): sin eso, nadie puede ver si el e2e del Mac arrancó los de esta
// versión o unos viejos del daemon del desarrollador.
func TestE2EMacReleaseStatusDiceKernelEImagen(t *testing.T) {
	out, ok, gh, _ := correrVeredicto(t, 0, 0)
	if !ok || !strings.Contains(gh, "state=success") {
		t.Fatalf("con 92 y 95 en verde no publicó success (ok=%v):\n%s\n%s", ok, gh, out)
	}
	for _, w := range []string{"vmlinux aaaaaaaaaaaa", "min bbbbbbbbbbbb"} {
		if !strings.Contains(gh, w) {
			t.Errorf("la descripción del status no lleva %q:\n%s", w, gh)
		}
	}
}

// H-18: un vmlinux que no es el de kernel.pin de este commit no gana el sello
// (el del daemon de quien lo corre, o el de la release anterior, puede ser de
// otra versión). kernel_del_pin lee la cadena «Linux version» del binario.
func TestKernelDelPin(t *testing.T) {
	dir := t.TempDir()
	pin := filepath.Join(dir, "kernel.pin")
	escribir(t, pin, "# comentario\nKERNEL_VERSION=6.1.140\nKERNEL_SHA256=00\n", 0o644)
	vm := func(nombre, banner string) string {
		p := filepath.Join(dir, nombre)
		b := append([]byte{0x7f, 0, 1, 2, 0xff}, []byte(banner)...)
		b = append(b, 0, 0xfe, 3)
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	correr := func(vmlinux string) (string, bool) {
		cmd := exec.Command("bash", "-c", `. ./lib-e2e-upgrade.sh && kernel_del_pin "$1" "$2"`, "x", vmlinux, pin)
		out, err := cmd.CombinedOutput()
		return string(out), err == nil
	}
	if out, ok := correr(vm("bueno", "Linux version 6.1.140-kindling (kindling@kindling) #1 SMP")); !ok {
		t.Errorf("el kernel del pin no pasó:\n%s", out)
	}
	for n, b := range map[string]string{
		"viejo":   "Linux version 6.1.139-kindling (kindling@kindling) #1 SMP",
		"prefijo": "Linux version 6.1.1400-kindling (kindling@kindling) #1 SMP",
		"otro":    "Linux version 6.1.140 (builder@ci) #1 SMP",
		"nada":    "no banner here",
	} {
		if out, ok := correr(vm(n, b)); ok {
			t.Errorf("%s: aceptado un kernel que no es el del pin:\n%s", n, out)
		}
	}
	// Y los dos caminos del e2e del Mac lo comprueban.
	for _, f := range []string{"e2e-mac-release.sh", "../.github/workflows/e2e-mac.yml"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "kernel_del_pin ") {
			t.Errorf("%s no comprueba el kernel con kernel_del_pin", f)
		}
	}
}
