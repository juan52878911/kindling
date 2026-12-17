package main

// kling graph from-compose: traduce un compose.yaml a un fichero de grafo
// (docs/grafos.md#desde-un-composeyaml). Servicios → nodos; depends_on →
// aristas link (a cada puerto del destino) y depends (la sonda de listo);
// volúmenes con nombre → volúmenes de kling; healthcheck → depends con puerto.
//
// Un nodo de grafo no lleva entorno ni comando: viven en la imagen. Por eso la
// traducción tiene dos salidas: el grafo y las órdenes previas (kling volume
// create, kling image import -e … -- cmd…). Lo que no tiene equivalente se
// avisa, una línea por cosa, nunca se descarta en silencio.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/juan52878911/kindling/internal/oci"
	"github.com/juan52878911/kindling/pkg/api"
	"github.com/juan52878911/kindling/pkg/lazyre"
)

// traduccionCompose es el resultado de traducir un compose.
type traduccionCompose struct {
	Grafo   string   // el YAML del grafo
	Antes   []string // órdenes a correr antes de `graph up`
	Avisos  []string // una línea por cosa sin equivalente
	Proyect string
	// proyectoViejo es el nombre que un kling anterior daba a un proyecto de
	// más de maxNombreDNS (cortado sin hash); "" si no hubo que cortarlo.
	proyectoViejo string
	// Publica son los puertos publicados en el host por nodo (Host 0: uno
	// libre al azar, como `ports: "80"` en Docker). `graph up` no los publica;
	// `kling compose up` se los pide al daemon, en 127.0.0.1.
	Publica map[string][]api.PortPublish

	// etiquetas van en cada nodo del grafo (compose up: de qué compose es el
	// proyecto, ver labelComposeFile). Vacío en from-compose.
	etiquetas map[string]string

	// base es el directorio del compose: con él, un bind mount (./src:/app) es
	// una carpeta compartida rw del nodo. Vacío, se avisa y se salta.
	base string

	// vivos son los servicios traducidos, en orden, y por, todos por nombre
	// del compose: compose up los necesita para sus plantillas.
	vivos []*servicioCompose
	por   map[string]*servicioCompose
	// desde: nodo → plantilla de la que arranca en vez de su imagen
	// (compose up, ver compose_plantillas.go). Vacío en from-compose.
	desde map[string]string
	// saludTCP: el daemon no ejecuta healthchecks en las aristas depends
	// (sin api.CapabilityGraphHealth); service_healthy se aproxima con una
	// sonda TCP, como antes.
	saludTCP bool
}

// puertosDeImagen: los puertos de las imágenes de siempre, para un destino de
// depends_on que no declara ninguno (se avisa).
var puertosDeImagen = map[string]int{
	"postgres": 5432, "redis": 6379, "mysql": 3306, "mariadb": 3306,
	"mongo": 27017, "memcached": 11211, "rabbitmq": 5672,
}

var reDNSNodo = lazyre.New(`[^a-z0-9-]+`)

type servicioCompose struct {
	nombre  string // el del compose
	nodo    string // el del grafo
	imagen  string
	arch    string // de platform: (amd64|arm64); vacía = la del daemon
	puertos []int
	publ    []api.PortPublish // publicados en el host
	shares  []api.ShareSpec
	env     [][2]string
	cmd     []string
	entry   []string
	user    string
	restart string
	vcpus   int
	memMiB  int
	vols    []api.VolumeAttachment
	deps    []depCompose
	salud   []string // test del healthcheck, vacío si no hay
	// tiempos del healthcheck (interval, timeout, retries, start_period,
	// start_interval), como en una arista depends con health.
	saludT api.GraphHealth
	skip   bool
	// redes son las del compose (networks:); vacío es la "default". Dos
	// servicios se alcanzan si comparten una. sinRed: network_mode: none.
	redes  []string
	sinRed bool
	// refs son los servicios que su entorno nombra como host (db, @db:5432).
	refs map[string]bool
}

type depCompose struct {
	a    string // nombre en el compose
	cond string
}

// interpolarCompose resuelve $VAR, ${VAR}, ${VAR:-def}, ${VAR-def},
// ${VAR:+alt}, ${VAR+alt}, ${VAR:?msg}, ${VAR?msg} y $$ con lookup, como
// Docker Compose, incluidos los anidados (${A:-${B:-x}}): el defecto, la
// alternativa y el mensaje se interpolan a su vez, y solo la rama que se usa
// (una rama sin usar no avisa ni falla). Una variable sin valor ni defecto
// queda vacía y se avisa; ${VAR:?msg} (o ${VAR?msg}) sin valor es un error,
// con msg. Lo que no es una variable válida (${}, ${1A}, un ${ sin cerrar)
// se deja tal cual.
func interpolarCompose(src string, lookup func(string) (string, bool), aviso func(string)) (string, error) {
	var errs []error
	out := interpolarComposeRec(src, lookup, aviso, &errs)
	return out, errors.Join(errs...)
}

// interpolarArbol interpola los escalares de texto de v (lo que sale de
// parseYAML), no las claves: un valor sustituido sigue siendo un solo
// escalar, sin más YAML que leer.
func interpolarArbol(v any, lookup func(string) (string, bool), aviso func(string), errs *[]error) any {
	switch x := v.(type) {
	case string:
		return interpolarComposeRec(x, lookup, aviso, errs)
	case map[string]any:
		for _, k := range clavesOrd(x) {
			x[k] = interpolarArbol(x[k], lookup, aviso, errs)
		}
	case []any:
		for i := range x {
			x[i] = interpolarArbol(x[i], lookup, aviso, errs)
		}
	}
	return v
}

// esVerdad lee un booleano del compose: true, o el texto "true" que deja una
// variable interpolada (${RO:-true}).
func esVerdad(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		b, _ := escalarPlano(x).(bool)
		return b
	}
	return false
}

func interpolarComposeRec(src string, lookup func(string) (string, bool), aviso func(string), errs *[]error) string {
	var b strings.Builder
	for i := 0; i < len(src); {
		if src[i] != '$' || i+1 == len(src) {
			b.WriteByte(src[i])
			i++
			continue
		}
		switch n := src[i+1]; {
		case n == '$':
			b.WriteByte('$')
			i += 2
		case n == '{':
			fin := cierreVarCompose(src, i+2)
			if fin < 0 {
				b.WriteString(src[i:]) // ${ sin cerrar: literal
				return b.String()
			}
			if v, ok := expandirVarCompose(src[i+2:fin], lookup, aviso, errs); ok {
				b.WriteString(v)
			} else {
				b.WriteString(src[i : fin+1])
			}
			i = fin + 1
		case inicioNombreCompose(n):
			j := i + 1 + largoNombreCompose(src[i+1:])
			b.WriteString(valorVarCompose(src[i+1:j], lookup, aviso))
			i = j
		default:
			b.WriteByte('$')
			i++
		}
	}
	return b.String()
}

// cierreVarCompose da el índice de la } que cierra el ${ cuyo cuerpo empieza
// en desde, emparejando llaves (las de un ${ anidado, un $${ escapado o un
// JSON de defecto) y saltando los $$; -1 si no cierra.
func cierreVarCompose(src string, desde int) int {
	prof := 1
	for k := desde; k < len(src); k++ {
		switch {
		case src[k] == '$' && k+1 < len(src) && src[k+1] == '$':
			k++
		case src[k] == '{':
			prof++
		case src[k] == '}':
			if prof--; prof == 0 {
				return k
			}
		}
	}
	return -1
}

// expandirVarCompose resuelve el cuerpo de un ${...}; false si no es válido.
func expandirVarCompose(cuerpo string, lookup func(string) (string, bool), aviso func(string), errs *[]error) (string, bool) {
	l := largoNombreCompose(cuerpo)
	if l == 0 || !inicioNombreCompose(cuerpo[0]) {
		return "", false
	}
	nombre, resto := cuerpo[:l], cuerpo[l:]
	if resto == "" {
		return valorVarCompose(nombre, lookup, aviso), true
	}
	op := ""
	for _, o := range []string{":-", ":?", ":+", "-", "?", "+"} {
		if strings.HasPrefix(resto, o) {
			op = o
			break
		}
	}
	if op == "" {
		return "", false
	}
	arg := func() string { return interpolarComposeRec(resto[len(op):], lookup, aviso, errs) }
	v, ok := lookup(nombre)
	switch op {
	case ":-", "-":
		if !ok || (op == ":-" && v == "") {
			return arg(), true
		}
		return v, true
	case ":?", "?":
		if !ok || (op == ":?" && v == "") {
			msg := arg()
			if msg == "" {
				msg = "required variable " + nombre + " is missing a value"
			}
			*errs = append(*errs, fmt.Errorf("variable %s: %s", nombre, msg))
			return "", true
		}
		return v, true
	default: // ":+", "+"
		if (op == "+" && ok) || v != "" {
			return arg(), true
		}
		return "", true
	}
}

func valorVarCompose(nombre string, lookup func(string) (string, bool), aviso func(string)) string {
	v, ok := lookup(nombre)
	if !ok {
		aviso(fmt.Sprintf("variable %s is not set; using an empty value", nombre))
	}
	return v
}

func inicioNombreCompose(c byte) bool {
	return c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z')
}

// largoNombreCompose: cuántos bytes del principio de s forman un nombre
// [A-Za-z0-9_]* (quien llama mira que empiece por letra o _).
func largoNombreCompose(s string) int {
	k := 0
	for k < len(s) && (inicioNombreCompose(s[k]) || (s[k] >= '0' && s[k] <= '9')) {
		k++
	}
	return k
}

// leerDotEnv lee el fichero de variables (.env) del directorio del compose:
// KEY=valor por línea, con # de comentario, `export ` delante y comillas
// opcionales. No existir no es un error.
func leerDotEnv(dir string) (map[string]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, ficheroVariables))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i, l := range strings.Split(string(b), "\n") {
		l = strings.TrimSpace(strings.TrimSuffix(l, "\r"))
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		l = strings.TrimPrefix(l, "export ")
		k, v, ok := strings.Cut(l, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			return nil, fmt.Errorf("%s line %d: expected KEY=value", ficheroVariables, i+1)
		}
		v = strings.TrimSpace(v)
		switch {
		case len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"':
			v = strings.NewReplacer(`\n`, "\n", `\"`, `"`, `\\`, `\`).Replace(v[1 : len(v)-1])
		case len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'':
			v = v[1 : len(v)-1]
		default:
			// Un comentario tras el valor: " #" (como Docker Compose).
			if j := strings.Index(v, " #"); j >= 0 {
				v = strings.TrimSpace(v[:j])
			}
		}
		out[k] = v
	}
	return out, nil
}

// ficheroVariables es el que lee Docker Compose junto al compose.
const ficheroVariables = ".env"

// conDotEnv es lookup con el fichero de variables de dir debajo: el entorno
// de la shell manda sobre el fichero, como en Docker Compose.
func conDotEnv(dir string, lookup func(string) (string, bool)) (func(string) (string, bool), error) {
	env, err := leerDotEnv(dir)
	if err != nil || len(env) == 0 {
		return lookup, err
	}
	return func(k string) (string, bool) {
		if v, ok := lookup(k); ok {
			return v, true
		}
		v, ok := env[k]
		return v, ok
	}, nil
}

// traducirCompose convierte el contenido de un compose.yaml. proyecto es el
// nombre del grafo si el fichero no lleva name: (o siempre, con forzar).
func traducirCompose(datos []byte, proyecto string, forzar bool, lookup func(string) (string, bool)) (*traduccionCompose, error) {
	return traducirComposeEn(datos, proyecto, forzar, lookup, "")
}

// traducirComposeEn es traducirCompose con el directorio del compose, del que
// cuelgan los bind mounts relativos (ver traduccionCompose.base).
func traducirComposeEn(datos []byte, proyecto string, forzar bool, lookup func(string) (string, bool), base string) (*traduccionCompose, error) {
	t := &traduccionCompose{base: base, Publica: map[string][]api.PortPublish{}}
	avisa := func(f string, a ...any) { t.Avisos = append(t.Avisos, "warning: "+fmt.Sprintf(f, a...)) }

	// Primero se parsea y después se interpola cada escalar, como Docker
	// Compose: interpolado sobre el texto, un valor con " #" se cortaba (el
	// resto era un comentario) y uno con ": " o un salto de línea metía
	// claves que el fichero no tenía.
	raiz, err := parseYAML(datos)
	if err != nil {
		return nil, err
	}
	var errsI []error
	raiz = interpolarArbol(raiz, lookup, func(s string) { avisa("%s", s) }, &errsI)
	if err := errors.Join(errsI...); err != nil {
		return t, err
	}
	top, ok := raiz.(map[string]any)
	if !ok {
		return nil, errors.New("a compose file is a map with a services: section")
	}
	if n, ok := top["name"].(string); ok && n != "" && !forzar {
		proyecto = n
	}
	n, cortado := nombreDNSCortado(proyecto)
	if cortado {
		avisa("project name %s is over %d characters: it is %s", proyecto, maxNombreDNS, n)
		t.proyectoViejo = nombreDNSViejo(proyecto)
	}
	proyecto = n
	if err := api.ValidateGraphName(proyecto); err != nil {
		return nil, fmt.Errorf("graph name %q: %w (use -name)", proyecto, err)
	}
	t.Proyect = proyecto
	servs, ok := top["services"].(map[string]any)
	if !ok || len(servs) == 0 {
		return nil, errors.New("no services: section")
	}

	for _, k := range clavesOrd(top) {
		switch k {
		case "services", "name", "version":
		case "volumes", "networks":
		case "secrets", "configs":
			avisa("top-level %s: not supported; its values are not carried to the nodes", k)
		default:
			if !strings.HasPrefix(k, "x-") {
				avisa("top-level %s: not supported", k)
			}
		}
	}

	// Volúmenes con nombre declarados.
	declarados := map[string]string{} // compose → kling
	if vm, ok := top["volumes"].(map[string]any); ok {
		for _, n := range clavesOrd(vm) {
			kn := nombreVolumen(proyecto + "-" + n)
			declarados[n] = kn
			if cfg, ok := vm[n].(map[string]any); ok {
				for _, ck := range clavesOrd(cfg) {
					switch ck {
					case "name":
						avisa("volume %s: name: not supported (it is created as %s)", n, kn)
					default:
						avisa("volume %s: %s: not supported", n, ck)
					}
				}
			}
			t.Antes = append(t.Antes, "kling volume create "+kn)
		}
	}

	// Redes declaradas: solo dicen quién alcanza a quién (ver alcanza).
	redes := map[string]bool{"default": true}
	if nm, ok := top["networks"].(map[string]any); ok {
		for _, n := range clavesOrd(nm) {
			redes[n] = true
			if cfg, ok := nm[n].(map[string]any); ok {
				for _, ck := range clavesOrd(cfg) {
					avisa("network %s: %s: not supported (a network here only says which services reach each other)", n, ck)
				}
			}
		}
	}

	porNombre := map[string]*servicioCompose{}
	var orden []string
	usados := map[string]string{}
	for _, n := range clavesOrd(servs) {
		def, ok := servs[n].(map[string]any)
		if !ok {
			avisa("service %s: empty definition; skipped", n)
			continue
		}
		s := &servicioCompose{nombre: n, nodo: nombreDNS(n)}
		if s.nodo != n {
			avisa("service %s: renamed to node %q (a node is a DNS label: lowercase letters, digits and '-')", n, s.nodo)
		}
		if o, dup := usados[s.nodo]; dup {
			avisa("service %s: node name %q already used by %s; skipped", n, s.nodo, o)
			continue
		}
		usados[s.nodo] = n
		t.servicio(s, def, proyecto, declarados, avisa)
		// La referencia va tal cual a kling image import: tiene que ser una
		// referencia de imagen (y no, por ejemplo, algo que empiece por "-").
		if !s.skip {
			if _, err := oci.ParseImageRef(s.imagen); err != nil {
				return t, fmt.Errorf("service %s: image: %w", n, err)
			}
		}
		for _, r := range s.redes {
			if !redes[r] {
				avisa("service %s: networks: %s is not declared at the top level; used as is", n, r)
			}
		}
		porNombre[n] = s
		orden = append(orden, n)
	}

	// depends_on hacia servicios saltados o inexistentes.
	for _, n := range orden {
		s := porNombre[n]
		var ok []depCompose
		for _, d := range s.deps {
			if o := porNombre[d.a]; o == nil || o.skip {
				avisa("service %s: depends_on %s: no such translated service; dropped", n, d.a)
				continue
			}
			ok = append(ok, d)
		}
		s.deps = ok
	}

	// Puertos inferidos para los servicios sin ninguno: como en la red de un
	// proyecto de Docker, cualquiera de los demás puede querer llegar a él.
	for _, n := range orden {
		o := porNombre[n]
		if o.skip || len(o.puertos) > 0 {
			continue
		}
		if p, ok := puertosDeImagen[imagenBase(o.imagen)]; ok {
			o.puertos = []int{p}
			avisa("service %s: no ports; assuming %d from image %s so the other services can reach it", o.nombre, p, o.imagen)
		}
	}

	// Referencias por nombre en el entorno: db → db.graph, para todo servicio
	// que se alcanza (comparte red), no solo los de depends_on.
	for _, n := range orden {
		s := porNombre[n]
		alcanzables := map[string]*servicioCompose{}
		for m, o := range porNombre {
			if m != n && alcanza(s, o) {
				alcanzables[m] = o
			}
		}
		for i, kv := range s.env {
			nv, cambios := reescribirHosts(kv[0], kv[1], alcanzables)
			for _, c := range cambios {
				if s.refs == nil {
					s.refs = map[string]bool{}
				}
				s.refs[c] = true
				avisa("service %s: environment %s: host %q rewritten to %q (a node is reached as <node>.%s)", n, kv[0], c, c+"."+api.GraphDomain, api.GraphDomain)
			}
			s.env[i][1] = nv
		}
	}

	var vivos []*servicioCompose
	for _, n := range orden {
		if s := porNombre[n]; !s.skip {
			vivos = append(vivos, s)
		}
	}
	if len(vivos) == 0 {
		return nil, errors.New("no service could be translated")
	}

	// Órdenes de import.
	for _, s := range vivos {
		t.Antes = append(t.Antes, ordenImport(s, proyecto))
		if len(s.publ) > 0 {
			t.Publica[s.nodo] = s.publ
		}
	}
	sort.SliceStable(t.Antes, func(i, j int) bool {
		return strings.HasPrefix(t.Antes[i], "kling volume") && !strings.HasPrefix(t.Antes[j], "kling volume")
	})

	t.vivos, t.por = vivos, porNombre
	t.Grafo = grafoDeCompose(t, proyecto, vivos, porNombre, avisa)
	// Se valida con el mismo camino que `graph up`: lo que sale se levanta.
	if _, err := leerGrafo(proyecto+".yaml", []byte(t.Grafo), nil); err != nil {
		return t, fmt.Errorf("the translated graph is not valid: %w", err)
	}
	return t, nil
}

// servicio rellena s con lo que entiende de def y avisa del resto.
func (t *traduccionCompose) servicio(s *servicioCompose, def map[string]any, proyecto string, vols map[string]string, avisa func(string, ...any)) {
	pre := "service " + s.nombre + ": "
	if img, ok := def["image"].(string); ok {
		s.imagen = img
	}
	if _, ok := def["build"]; ok {
		if s.imagen == "" {
			avisa("%sbuild: not supported and no image: to use; service skipped (build the image and import it with kling image import)", pre)
			s.skip = true
			return
		}
		avisa("%sbuild: not supported; using image %s as is", pre, s.imagen)
	}
	if s.imagen == "" {
		avisa("%sno image: or build:; service skipped", pre)
		s.skip = true
		return
	}
	for _, k := range clavesOrd(def) {
		v := def[k]
		switch k {
		case "image", "build":
		case "ports", "expose":
			t.puertosDe(s, k, v, pre, avisa)
		case "environment":
			t.entorno(s, v, pre, avisa)
		case "platform":
			switch p, _ := v.(string); p {
			case "linux/amd64", "linux/x86_64":
				s.arch = "amd64"
			case "linux/arm64", "linux/arm64/v8", "linux/aarch64":
				s.arch = "arm64"
			default:
				avisa("%splatform: %v: only linux/amd64 and linux/arm64", pre, v)
			}
		case "command":
			s.cmd = argvCompose(v)
		case "entrypoint":
			s.entry = argvCompose(v)
		case "user":
			s.user = fmt.Sprint(v)
		case "restart":
			switch fmt.Sprint(v) {
			case "always", "unless-stopped":
				s.restart = "always"
			case "on-failure":
				s.restart = "on-failure"
			case "no", "false":
				s.restart = "no"
			default:
				avisa("%srestart: %v: not supported", pre, v)
			}
		case "depends_on":
			t.dependencias(s, v, pre, avisa)
		case "volumes":
			t.volumes(s, v, vols, pre, avisa)
		case "healthcheck":
			t.healthcheck(s, v, pre, avisa)
		case "mem_limit", "mem_reservation":
			if k == "mem_reservation" {
				avisa("%s%s: not supported", pre, k)
				break
			}
			s.memMiB = memoriaMiB(fmt.Sprint(v), pre+k, avisa)
		case "cpus":
			if f, err := strconv.ParseFloat(fmt.Sprint(v), 64); err == nil && f > 0 {
				s.vcpus = int(math.Ceil(f))
			} else {
				avisa("%scpus: %v: not a number", pre, v)
			}
		case "deploy":
			t.deploy(s, v, pre, avisa)
		case "networks":
			t.redesDe(s, v, pre, avisa)
		case "network_mode":
			switch m := fmt.Sprint(v); m {
			case "bridge", "default":
			case "none":
				s.sinRed = true
			default:
				avisa("%snetwork_mode: %s: %s", pre, m, motivoNoSoportado(k))
			}
		case "privileged", "cap_add", "cap_drop", "devices", "pid", "ipc",
			"security_opt", "sysctls", "ulimits", "tmpfs", "extra_hosts", "dns", "init",
			"working_dir", "hostname", "container_name", "env_file", "labels",
			"profiles", "links", "stdin_open", "tty", "stop_grace_period", "stop_signal",
			"logging", "shm_size", "pull_policy", "secrets", "configs", "domainname",
			"read_only", "group_add", "extends", "scale":
			avisa("%s%s: %s", pre, k, motivoNoSoportado(k))
		default:
			if !strings.HasPrefix(k, "x-") {
				avisa("%s%s: not supported", pre, k)
			}
		}
	}
}

func motivoNoSoportado(k string) string {
	switch k {
	case "privileged", "cap_add", "cap_drop", "devices", "security_opt", "pid", "ipc":
		return "not supported (a node is a microVM with its own kernel; there is no host privilege to grant)"
	case "network_mode", "links", "extra_hosts", "dns", "hostname", "domainname":
		return "not supported (a service reaches the others of its networks only by edges, as <node>.graph)"
	case "env_file":
		return "not read; put the variables in environment: or bake them with kling image import -env-file"
	case "labels":
		return "not carried (labels of a node are reserved for the daemon here)"
	case "container_name":
		return "ignored (the machine is called <graph>-<node>)"
	case "working_dir":
		return "not supported (use the image's WORKDIR)"
	case "profiles", "scale", "extends":
		return "not supported"
	case "tmpfs", "shm_size", "ulimits", "sysctls":
		return "not carried to the node (see kling image import -ulimit / -sysctl)"
	}
	return "not supported"
}

// maxRangoPuertos: un rango de ports:/expose: más largo no se expande (cada
// puerto publicado es un listener del daemon).
const maxRangoPuertos = 1024

func (t *traduccionCompose) puertosDe(s *servicioCompose, k string, v any, pre string, avisa func(string, ...any)) {
	l, ok := v.([]any)
	if !ok {
		avisa("%s%s: expected a list", pre, k)
		return
	}
	for _, e := range l {
		var spec string
		switch x := e.(type) {
		case map[string]any:
			// Sintaxis larga: [host_ip:][published:]target[/protocol].
			spec = fmt.Sprint(x["target"])
			ip, _ := x["host_ip"].(string)
			if p, ok := x["published"]; ok && p != nil {
				spec = fmt.Sprintf("%v:%s", p, spec)
			} else if ip != "" {
				spec = ":" + spec
			}
			if ip != "" {
				spec = ip + ":" + spec
			}
			if pr, _ := x["protocol"].(string); pr != "" {
				spec += "/" + strings.ToLower(pr)
			}
		default:
			spec = fmt.Sprint(e)
		}
		spec = strings.TrimSuffix(spec, "/tcp")
		udp := strings.HasSuffix(spec, "/udp")
		if udp && k != "ports" {
			avisa("%s%s: %s: UDP is not supported between services (only published, ports:)", pre, k, spec)
			continue
		}
		spec = strings.TrimSuffix(spec, "/udp")
		parts := strings.Split(spec, ":")
		guests, ok := rangoPuertos(parts[len(parts)-1])
		if !ok {
			avisa("%s%s: %s: not a port", pre, k, spec)
			continue
		}
		if len(guests) > maxRangoPuertos {
			avisa("%s%s: %s: port range longer than %d; not carried", pre, k, spec, maxRangoPuertos)
			continue
		}
		// "80" (sin host) o "127.0.0.1::80": uno libre al azar, como Docker.
		hosts := make([]int, len(guests))
		if k == "ports" {
			if len(parts) > 2 {
				if ip := strings.Join(parts[:len(parts)-2], ":"); ip != "127.0.0.1" && ip != "localhost" {
					avisa("%sports: %s: published on 127.0.0.1 only, not on %s (kindling never publishes on other interfaces)", pre, spec, ip)
				}
			}
			if len(parts) > 1 {
				if hs := parts[len(parts)-2]; hs != "" {
					hr, ok := rangoPuertos(hs)
					switch {
					case !ok:
						avisa("%sports: %s: host port not understood", pre, spec)
						continue
					case len(hr) == len(guests):
						hosts = hr
					case len(guests) == 1:
						// Docker prueba los del rango hasta dar con uno libre;
						// aquí, el primero.
						hosts = hr[:1]
						avisa("%sports: %s: published on 127.0.0.1:%d, the first port of the host range", pre, spec, hr[0])
					default:
						avisa("%sports: %s: host and container port ranges differ in length", pre, spec)
						continue
					}
				}
			}
		}
		for i, p := range guests {
			if p == api.GuestPort {
				avisa("%s%s: %s: port %d is the kindling guest agent; no edge can reach it", pre, k, spec, p)
				continue
			}
			if k == "ports" {
				h := hosts[i]
				q := api.PortPublish{Host: h, Guest: p}
				if udp {
					q.Proto = api.ProtoUDP
				}
				// El mismo puerto del host en otra IP (127.0.0.1:80 y
				// 192.168.1.5:80, o la IPv4 y la IPv6) es aquí uno solo.
				if h != 0 && slices.ContainsFunc(s.publ, func(o api.PortPublish) bool { return o.Host == h && o.ProtoOr() == q.ProtoOr() }) {
					if !slices.Contains(s.publ, q) {
						avisa("%sports: %s: 127.0.0.1:%d is already published for another container port; skipped (kindling publishes on 127.0.0.1 only)", pre, spec, h)
					}
					continue
				}
				donde := "127.0.0.1:" + strconv.Itoa(h)
				if h == 0 {
					donde = "a free 127.0.0.1 port"
				}
				s.publ = append(s.publ, q)
				if udp {
					avisa("%sports: %s: graph up does not publish it on the host (kling compose up does, on %s/udp; Linux only)", pre, spec, donde)
					continue // las aristas son TCP: no es un puerto del nodo
				}
				avisa("%sports: %s: graph up does not publish it on the host (kling compose up does, on %s)", pre, spec, donde)
			}
			if !slicesHas(s.puertos, p) {
				s.puertos = append(s.puertos, p)
			}
		}
	}
	sort.Ints(s.puertos)
}

// rangoPuertos lee "80" o "8000-8010" (incluidos); false si no son puertos.
func rangoPuertos(s string) ([]int, bool) {
	a, b, esRango := strings.Cut(s, "-")
	if !esRango {
		b = a
	}
	i, err1 := strconv.Atoi(a)
	j, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || i < 1 || j > 65535 || j < i {
		return nil, false
	}
	out := make([]int, 0, j-i+1)
	for p := i; p <= j; p++ {
		out = append(out, p)
	}
	return out, true
}

func (t *traduccionCompose) entorno(s *servicioCompose, v any, pre string, avisa func(string, ...any)) {
	add := func(k, val string) { s.env = append(s.env, [2]string{k, val}) }
	switch x := v.(type) {
	case map[string]any:
		for _, k := range clavesOrd(x) {
			if x[k] == nil {
				avisa("%senvironment %s: no value (it would come from the host's environment); not carried", pre, k)
				continue
			}
			add(k, fmt.Sprint(x[k]))
		}
	case []any:
		for _, e := range x {
			kv := fmt.Sprint(e)
			k, val, ok := strings.Cut(kv, "=")
			if !ok {
				avisa("%senvironment %s: no value (it would come from the host's environment); not carried", pre, kv)
				continue
			}
			add(k, val)
		}
		sort.SliceStable(s.env, func(i, j int) bool { return s.env[i][0] < s.env[j][0] })
	default:
		avisa("%senvironment: expected a map or a list", pre)
	}
	if len(s.env) > 0 {
		avisa("%senvironment: a node has no environment of its own; the %d variable(s) are baked into the image with kling image import -e (every copy of it sees them)", pre, len(s.env))
	}
}

// redesDe lee el networks: de un servicio: una lista o un mapa (sus opciones,
// aliases o ipv4_address, no se llevan).
func (t *traduccionCompose) redesDe(s *servicioCompose, v any, pre string, avisa func(string, ...any)) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			s.redes = append(s.redes, fmt.Sprint(e))
		}
	case map[string]any:
		for _, n := range clavesOrd(x) {
			s.redes = append(s.redes, n)
			if m, ok := x[n].(map[string]any); ok {
				for _, mk := range clavesOrd(m) {
					avisa("%snetworks %s: %s: not supported", pre, n, mk)
				}
			}
		}
	default:
		avisa("%snetworks: expected a list or a map", pre)
	}
	sort.Strings(s.redes)
}

// alcanza dice si s llega a o por la red del proyecto: los dos tienen red y
// comparten una (sin networks:, la "default" de Docker Compose).
func alcanza(s, o *servicioCompose) bool {
	if s == o || s.sinRed || o.sinRed {
		return false
	}
	rs, ro := s.redes, o.redes
	if len(rs) == 0 {
		rs = []string{"default"}
	}
	if len(ro) == 0 {
		ro = []string{"default"}
	}
	for _, r := range rs {
		if slices.Contains(ro, r) {
			return true
		}
	}
	return false
}

func (t *traduccionCompose) dependencias(s *servicioCompose, v any, pre string, avisa func(string, ...any)) {
	switch x := v.(type) {
	case []any:
		for _, e := range x {
			s.deps = append(s.deps, depCompose{a: fmt.Sprint(e), cond: "service_started"})
		}
	case map[string]any:
		for _, n := range clavesOrd(x) {
			c := "service_started"
			if m, ok := x[n].(map[string]any); ok {
				if cc, ok := m["condition"].(string); ok {
					c = cc
				}
				for _, mk := range clavesOrd(m) {
					if mk != "condition" {
						avisa("%sdepends_on %s: %s: not supported", pre, n, mk)
					}
				}
			}
			switch c {
			case "service_started", "service_healthy":
			case "service_completed_successfully":
				avisa("%sdepends_on %s: service_completed_successfully: not supported; treated as service_started", pre, n)
				c = "service_started"
			default:
				avisa("%sdepends_on %s: condition %q: not supported; treated as service_started", pre, n, c)
				c = "service_started"
			}
			s.deps = append(s.deps, depCompose{a: n, cond: c})
		}
	default:
		avisa("%sdepends_on: expected a list or a map", pre)
	}
	sort.SliceStable(s.deps, func(i, j int) bool { return s.deps[i].a < s.deps[j].a })
}

func (t *traduccionCompose) volumes(s *servicioCompose, v any, decl map[string]string, pre string, avisa func(string, ...any)) {
	l, ok := v.([]any)
	if !ok {
		avisa("%svolumes: expected a list", pre)
		return
	}
	for _, e := range l {
		var src, dst string
		var ro bool
		desc := fmt.Sprint(e)
		switch x := e.(type) {
		case map[string]any:
			typ := fmt.Sprint(x["type"])
			src, dst = fmt.Sprint(x["source"]), fmt.Sprint(x["target"])
			ro = esVerdad(x["read_only"])
			desc = src + ":" + dst
			if typ != "volume" {
				avisa("%svolumes: %s: type %s is not supported (only named volumes)", pre, desc, typ)
				continue
			}
		default:
			p := strings.Split(desc, ":")
			switch len(p) {
			case 1:
				avisa("%svolumes: %s: an anonymous volume has no equivalent; declare a named one", pre, desc)
				continue
			case 3:
				ro = p[2] == "ro"
				if p[2] != "ro" && p[2] != "rw" {
					avisa("%svolumes: %s: option %q is not supported", pre, desc, p[2])
				}
				fallthrough
			case 2:
				src, dst = p[0], p[1]
			default:
				avisa("%svolumes: %s: not understood", pre, desc)
				continue
			}
		}
		if strings.ContainsAny(src[:min(1, len(src))], "./~") {
			if t.base == "" || strings.HasPrefix(src, "~") {
				avisa("%svolumes: %s: bind mounts are not supported here (kling compose up makes them live shares; or use a named volume)", pre, desc)
				continue
			}
			abs := src
			if !filepath.IsAbs(abs) {
				abs = filepath.Join(t.base, src)
			}
			if fi, err := os.Stat(abs); err != nil || !fi.IsDir() {
				avisa("%svolumes: %s: only directories can be shared (a single file, or missing); skipped", pre, desc)
				continue
			}
			mode := "rw"
			if ro {
				mode = "ro"
			}
			s.shares = append(s.shares, api.ShareSpec{Source: filepath.Clean(abs), Mount: dst, Mode: mode})
			avisa("%svolumes: %s: live %s share of %s (it must be under daemon.share_roots)", pre, desc, mode, filepath.Clean(abs))
			continue
		}
		kn, ok := decl[src]
		if !ok {
			avisa("%svolumes: %s: %q is not declared under top-level volumes; skipped", pre, desc, src)
			continue
		}
		s.vols = append(s.vols, api.VolumeAttachment{Name: kn, Mount: dst, ReadOnly: ro})
		// Un volumen de kling es un ext4 recién hecho, con lost+found: initdb
		// no inicializa en la raíz de un punto de montaje.
		if imagenBase(s.imagen) == "postgres" && dst == "/var/lib/postgresql/data" && !ro {
			if !slices.ContainsFunc(s.env, func(kv [2]string) bool { return kv[0] == "PGDATA" }) {
				s.env = append(s.env, [2]string{"PGDATA", dst + "/pgdata"})
				avisa("%svolumes: %s: a new volume has a lost+found that initdb refuses; PGDATA=%s/pgdata is set (baked into the image)", pre, desc, dst)
			}
		}
	}
}

func (t *traduccionCompose) healthcheck(s *servicioCompose, v any, pre string, avisa func(string, ...any)) {
	m, ok := v.(map[string]any)
	if !ok {
		avisa("%shealthcheck: expected a map", pre)
		return
	}
	desactivado := false
	defer func() {
		// disable: true gana a test, vaya antes o después en el fichero.
		if desactivado {
			s.salud = nil
		}
	}()
	for _, k := range clavesOrd(m) {
		switch k {
		case "test":
			switch x := m[k].(type) {
			case string:
				s.salud = []string{x}
			case []any:
				for _, a := range x {
					s.salud = append(s.salud, fmt.Sprint(a))
				}
			}
			if len(s.salud) == 1 && s.salud[0] == "NONE" || len(s.salud) == 0 {
				s.salud = nil
			}
		case "disable":
			if esVerdad(m[k]) {
				desactivado = true
			}
		case "interval", "timeout", "start_period", "start_interval":
			d, err := time.ParseDuration(fmt.Sprint(m[k]))
			if err != nil || d < 0 {
				avisa("%shealthcheck %s: %v: not a duration (like 5s or 1m30s)", pre, k, m[k])
				continue
			}
			switch k {
			case "interval":
				s.saludT.IntervalMS = int(d.Milliseconds())
			case "timeout":
				s.saludT.TimeoutSeconds = max(int(math.Ceil(d.Seconds())), 1)
			case "start_period":
				s.saludT.StartPeriodSeconds = int(math.Ceil(d.Seconds()))
			case "start_interval":
				s.saludT.StartIntervalMS = int(d.Milliseconds())
			}
		case "retries":
			n, err := strconv.Atoi(fmt.Sprint(m[k]))
			if err != nil || n < 0 {
				avisa("%shealthcheck retries: %v: not a count", pre, m[k])
				continue
			}
			s.saludT.Retries = n
		default:
			avisa("%shealthcheck %s: not supported", pre, k)
		}
	}
	acotarSalud(&s.saludT, pre, avisa)
}

// acotarSalud lleva los tiempos de un healthcheck a los topes del daemon
// (api.GraphHealthMax*), con un aviso: Docker acepta retries: 120, y el
// daemon rechazaría el grafo entero.
func acotarSalud(h *api.GraphHealth, pre string, avisa func(string, ...any)) {
	tope := func(v *int, lim int, que, unidad string) {
		if *v > lim {
			avisa("%shealthcheck %s: %d%s is over the limit; using %d%s", pre, que, *v, unidad, lim, unidad)
			*v = lim
		}
	}
	tope(&h.Retries, api.GraphHealthMaxRetries, "retries", "")
	tope(&h.TimeoutSeconds, api.GraphHealthMaxTimeoutSeconds, "timeout", "s")
	tope(&h.StartPeriodSeconds, api.GraphHealthMaxStartPeriodSeconds, "start_period", "s")
	tope(&h.IntervalMS, api.GraphHealthMaxIntervalMS, "interval", "ms")
	tope(&h.StartIntervalMS, api.GraphHealthMaxIntervalMS, "start_interval", "ms")
	if minimo := int(api.GraphHealthMinStartInterval.Milliseconds()); h.StartIntervalMS > 0 && h.StartIntervalMS < minimo {
		avisa("%shealthcheck start_interval: %dms is under the minimum; using %dms", pre, h.StartIntervalMS, minimo)
		h.StartIntervalMS = minimo
	}
}

func (t *traduccionCompose) deploy(s *servicioCompose, v any, pre string, avisa func(string, ...any)) {
	m, ok := v.(map[string]any)
	if !ok {
		avisa("%sdeploy: expected a map", pre)
		return
	}
	for _, k := range clavesOrd(m) {
		if k != "resources" {
			avisa("%sdeploy %s: not supported", pre, k)
			continue
		}
		r, _ := m[k].(map[string]any)
		for _, rk := range clavesOrd(r) {
			lim, _ := r[rk].(map[string]any)
			if rk != "limits" {
				avisa("%sdeploy resources %s: not supported", pre, rk)
				continue
			}
			for _, lk := range clavesOrd(lim) {
				switch lk {
				case "memory":
					s.memMiB = memoriaMiB(fmt.Sprint(lim[lk]), pre+"deploy memory", avisa)
				case "cpus":
					if f, err := strconv.ParseFloat(fmt.Sprint(lim[lk]), 64); err == nil && f > 0 {
						s.vcpus = int(math.Ceil(f))
					} else {
						avisa("%sdeploy cpus: %v: not a number", pre, lim[lk])
					}
				default:
					avisa("%sdeploy limits %s: not supported", pre, lk)
				}
			}
		}
	}
}

// ordenImport es el `kling image import` del servicio: lleva su entorno,
// usuario, entrypoint, comando y política de reinicio.
func ordenImport(s *servicioCompose, proyecto string) string {
	return ordenImportCon(s, proyecto, true, true, true)
}

// ordenImportCon es la orden de import del servicio; sin entorno ni comando
// cuando los lleva la máquina (compose up con plantillas), y sin -replace
// cuando se confía en que import reconozca la misma receta.
func ordenImportCon(s *servicioCompose, proyecto string, conEntorno, conComando, replace bool) string {
	a := []string{"kling", "image", "import", comillaSh(s.imagen), "-name", proyecto + "-" + s.nodo}
	if replace {
		a = append(a, "-replace")
	}
	// En un daemon arm64, -arch amd64 emula con qemu-user (docs/imagenes-amd64.md).
	if s.arch != "" {
		a = append(a, "-arch", s.arch)
	}
	if s.user != "" {
		a = append(a, "-user", comillaSh(s.user))
	}
	if s.restart != "" {
		a = append(a, "-restart", s.restart)
	}
	for _, e := range s.entry {
		if !conComando {
			break
		}
		a = append(a, "-entrypoint", comillaSh(e))
	}
	for _, kv := range s.env {
		if !conEntorno {
			break
		}
		a = append(a, "-e", comillaSh(kv[0]+"="+kv[1]))
	}
	if len(s.cmd) > 0 && conComando {
		a = append(a, "--")
		for _, c := range s.cmd {
			a = append(a, comillaSh(c))
		}
	}
	return strings.Join(a, " ")
}

// grafoDeCompose emite el YAML del grafo, con las órdenes previas en la
// cabecera como comentario.
func grafoDeCompose(t *traduccionCompose, proyecto string, vivos []*servicioCompose, por map[string]*servicioCompose, avisa func(string, ...any)) string {
	var b strings.Builder
	b.WriteString("# Generated by kling graph from-compose. Run these first:\n")
	for _, l := range t.Antes {
		// Un entrypoint de bloque (|) lleva saltos dentro de sus comillas: cada
		// línea sigue en el comentario.
		b.WriteString("#   " + strings.ReplaceAll(l, "\n", "\n#   ") + "\n")
	}
	b.WriteString("name: " + yq(proyecto) + "\nnodes:\n")
	for _, s := range vivos {
		campos := []string{"image: " + yq(proyecto+"-"+s.nodo)}
		if p := t.desde[s.nodo]; p != "" {
			// Las vCPU y la memoria son las de la plantilla.
			campos = []string{"from: " + yq(p)}
		} else {
			if s.vcpus > 0 {
				campos = append(campos, "vcpus: "+strconv.Itoa(s.vcpus))
			}
			if s.memMiB > 0 {
				campos = append(campos, "mem_mib: "+strconv.Itoa(s.memMiB))
			}
			if exigeExec(s, vivos) && !t.saludTCP {
				// Su healthcheck se ejecuta dentro (arista depends con health).
				campos = append(campos, "allow_exec: true")
			}
		}
		if len(s.puertos) > 0 {
			ps := make([]string, len(s.puertos))
			for i, p := range s.puertos {
				ps[i] = strconv.Itoa(p)
			}
			campos = append(campos, "ports: ["+strings.Join(ps, ", ")+"]")
		}
		if len(s.vols) > 0 {
			vs := make([]string, len(s.vols))
			for i, v := range s.vols {
				vs[i] = "{name: " + yq(v.Name) + ", mount: " + yq(v.Mount)
				if v.ReadOnly {
					vs[i] += ", read_only: true"
				}
				vs[i] += "}"
			}
			campos = append(campos, "volumes: ["+strings.Join(vs, ", ")+"]")
		}
		if len(s.shares) > 0 {
			ss := make([]string, len(s.shares))
			for i, sh := range s.shares {
				ss[i] = "{source: " + yq(sh.Source) + ", mount: " + yq(sh.Mount) + ", mode: " + sh.Mode + "}"
			}
			campos = append(campos, "shares: ["+strings.Join(ss, ", ")+"]")
		}
		if len(t.etiquetas) > 0 {
			var ls []string
			for _, k := range clavesOrd(t.etiquetas) {
				ls = append(ls, k+": "+yq(t.etiquetas[k]))
			}
			campos = append(campos, "labels: {"+strings.Join(ls, ", ")+"}")
		}
		fmt.Fprintf(&b, "  %s: {%s}\n", s.nodo, strings.Join(campos, ", "))
	}

	// Enlaces: como en la red de un proyecto de Docker Compose, cada servicio
	// alcanza a todos los de sus redes, no solo a los de depends_on. Un
	// servicio cuyos enlaces no caben en el tope por nodo (sus proxies de
	// enlace) se queda con los que usa: depends_on y los hosts que nombra el
	// entorno; si no cabe el grafo entero, todos.
	enlaces := enlacesCompose(vivos, por, nil, avisa)
	var deps []string
	for _, s := range vivos {
		for _, d := range s.deps {
			o := por[d.a]
			if len(o.puertos) == 0 {
				avisa("service %s: depends_on %s: %s exposes no ports, so there is only an ordering edge (no link); add ports: to it", s.nombre, d.a, d.a)
			} else if !alcanza(s, o) {
				avisa("service %s: depends_on %s: they share no network; only an ordering edge", s.nombre, d.a)
			}
			dep := fmt.Sprintf("  - {from: %s, to: %s, kind: depends", s.nodo, o.nodo)
			if d.cond == "service_healthy" {
				puerto := 0
				for _, p := range o.puertos {
					if !puertoReservado(p) {
						puerto = p
						break
					}
				}
				switch {
				case len(o.salud) == 0:
					avisa("service %s: depends_on %s: service_healthy but %s has no healthcheck; waiting for it to be running only", s.nombre, d.a, d.a)
				case len(saludArgv(o.salud)) > 0 && !t.saludTCP:
					// El test de verdad, dentro del destino (api.GraphEdge.Health).
					h := o.saludT
					h.Test = saludArgv(o.salud)
					dep += ", health: " + saludYAML(h)
				case puerto == 0:
					avisa("service %s: depends_on %s: service_healthy with no port to probe; waiting for it to be running only", s.nombre, d.a)
				default:
					p := puertoDeSalud(o.salud, o.puertos, puerto)
					dep += fmt.Sprintf(", port: %d", p)
					avisa("service %s: depends_on %s: healthcheck %q approximated by a TCP probe on port %d", s.nombre, d.a, strings.Join(o.salud, " "), p)
				}
			}
			deps = append(deps, dep+"}")
		}
	}
	solo := map[string]bool{}
	if len(enlaces)+len(deps) > api.GraphMaxTotalEdges {
		avisa("the project network needs %d edges, over the limit of %d: only the links to depends_on and to the hosts named in environment are kept",
			len(enlaces)+len(deps), api.GraphMaxTotalEdges)
		for _, s := range vivos {
			solo[s.nombre] = true
		}
	} else {
		salen := map[string]int{}
		for _, l := range enlaces {
			salen[strings.Fields(strings.TrimPrefix(l, "  - {from: "))[0]]++
		}
		for _, s := range vivos {
			if n := salen[s.nodo+","]; n > api.GraphMaxEdges {
				avisa("service %s: reaching every service of its networks needs %d links, over the limit of %d per node: only those to depends_on and to the hosts named in environment are kept",
					s.nombre, n, api.GraphMaxEdges)
				solo[s.nombre] = true
			}
		}
	}
	if len(solo) > 0 {
		enlaces = enlacesCompose(vivos, por, solo, func(string, ...any) {})
	}
	aristas := append(enlaces, deps...)
	sort.SliceStable(aristas, func(i, j int) bool { return claveArista(aristas[i]) < claveArista(aristas[j]) })
	for _, s := range vivos {
		if len(s.salud) == 0 {
			continue
		}
		usado := false
		for _, x := range vivos {
			for _, d := range x.deps {
				if d.a == s.nombre && d.cond == "service_healthy" {
					usado = true
				}
			}
		}
		if !usado {
			avisa("service %s: healthcheck: nobody depends on it with service_healthy; not carried", s.nombre)
		}
	}
	if len(aristas) > 0 {
		b.WriteString("edges:\n" + strings.Join(aristas, "\n") + "\n")
	}
	return b.String()
}

// saludYAML es h como mapa de flujo del fichero del grafo.
func saludYAML(h api.GraphHealth) string {
	ts := make([]string, len(h.Test))
	for i, a := range h.Test {
		ts[i] = yq(a)
	}
	campos := []string{"test: [" + strings.Join(ts, ", ") + "]"}
	for _, c := range []struct {
		k string
		v int
	}{{"interval_ms", h.IntervalMS}, {"timeout_seconds", h.TimeoutSeconds}, {"retries", h.Retries},
		{"start_period_seconds", h.StartPeriodSeconds}, {"start_interval_ms", h.StartIntervalMS}} {
		if c.v > 0 {
			campos = append(campos, c.k+": "+strconv.Itoa(c.v))
		}
	}
	return "{" + strings.Join(campos, ", ") + "}"
}

// exigeExec dice si algún depends_on service_healthy ejecuta el test dentro
// de s: entonces su nodo necesita allow_exec.
func exigeExec(s *servicioCompose, vivos []*servicioCompose) bool {
	if len(saludArgv(s.salud)) == 0 {
		return false
	}
	for _, x := range vivos {
		for _, d := range x.deps {
			if d.a == s.nombre && d.cond == "service_healthy" {
				return true
			}
		}
	}
	return false
}

// puertoReservado: los puertos que no valen en una arista link (el DNS y el
// proxy de credenciales de la dirección del grafo).
func puertoReservado(p int) bool { return p == 53 || p == 80 || p == 443 }

// enlacesCompose son las aristas link de la red del proyecto: de cada
// servicio a cada puerto de cada servicio que comparte red con él. Un nodo
// alcanza un solo nodo por puerto: si dos destinos exponen el mismo, gana el
// de depends_on o el que nombra el entorno, y luego el primero por nombre.
// soloUsados deja solo esos (depends_on y entorno).
func enlacesCompose(vivos []*servicioCompose, por map[string]*servicioCompose, soloUsados map[string]bool, avisa func(string, ...any)) []string {
	var out []string
	for _, s := range vivos {
		usado := func(o *servicioCompose) bool {
			if s.refs[o.nombre] {
				return true
			}
			for _, d := range s.deps {
				if d.a == o.nombre {
					return true
				}
			}
			return false
		}
		var destinos []*servicioCompose
		for _, o := range vivos {
			if alcanza(s, o) && (!soloUsados[s.nombre] || usado(o)) {
				destinos = append(destinos, o)
			}
		}
		sort.SliceStable(destinos, func(i, j int) bool { return usado(destinos[i]) && !usado(destinos[j]) })
		quien := map[int]*servicioCompose{}
		for _, o := range destinos {
			for _, p := range o.puertos {
				if puertoReservado(p) {
					if usado(o) {
						avisa("service %s: reaching %s: port %d is reserved on the graph address; no link edge to it (expose the service on another port)", s.nombre, o.nombre, p)
					}
					continue
				}
				if prev := quien[p]; prev != nil {
					if usado(o) {
						avisa("service %s: reaching %s: port %d already reaches %s (a node reaches one node per port); no link edge to it", s.nombre, o.nombre, p, prev.nombre)
					}
					continue
				}
				quien[p] = o
				out = append(out, fmt.Sprintf("  - {from: %s, to: %s, kind: link, port: %d}", s.nodo, o.nodo, p))
			}
		}
	}
	return out
}

// claveArista ordena las aristas por origen y destino, y dentro de cada par
// los link antes que la depends: el orden de siempre.
func claveArista(l string) string {
	f := strings.Fields(strings.NewReplacer("{", " ", "}", " ", ",", " ").Replace(l))
	// - from: X to: Y kind: K ...
	k := ""
	if len(f) > 6 {
		orden := "1"
		if f[6] == "link" {
			orden = "0"
		}
		k = f[2] + "\x00" + f[4] + "\x00" + orden
	}
	return k
}

// puertoDeSalud: el puerto del destino que nombra el test del healthcheck, o
// el primero.
func puertoDeSalud(test []string, puertos []int, def int) int {
	txt := strings.Join(test, " ")
	for _, p := range puertos {
		if regexp.MustCompile(`(^|\D)` + strconv.Itoa(p) + `(\D|$)`).MatchString(txt) {
			return p
		}
	}
	return def
}

// reHostVar: una variable cuyo valor entero puede ser un host (DB_HOST,
// REDIS_HOSTNAME, SMTP_SERVER, API_ADDR). Un valor suelto igual al nombre de
// un servicio solo se reescribe en ellas: POSTGRES_USER=app con un servicio
// app es un usuario, no un host.
var reHostVar = lazyre.New(`(?i)(HOST|HOSTNAME|HOSTS|SERVER|SERVERS|ADDR|ADDRESS)$`)

// reescribirHosts cambia el nombre de un servicio usado como host en el valor
// de la variable k ("postgres://u:p@db:5432/x", "http://api:8081" en
// cualquiera; "db" suelto solo en una variable de host) por <nodo>.graph.
func reescribirHosts(k, v string, por map[string]*servicioCompose) (string, []string) {
	var cambios []string
	for _, n := range clavesOrd(por) {
		s := por[n]
		if s.skip {
			continue
		}
		if v == n && reHostVar.MatchString(k) {
			v = s.nodo + "." + api.GraphDomain
			cambios = append(cambios, n)
			continue
		}
		re := regexp.MustCompile(`(@|//)` + regexp.QuoteMeta(n) + `([:/?]|$)`)
		if re.MatchString(v) {
			v = re.ReplaceAllString(v, "${1}"+s.nodo+"."+api.GraphDomain+"${2}")
			cambios = append(cambios, n)
		}
	}
	return v, cambios
}

// maxNombreDNS es el largo de un nombre de grafo (api.ValidateGraphName).
const maxNombreDNS = 24

// nombreDNS normaliza s a un nombre de grafo o de nodo. Uno más largo que
// maxNombreDNS se corta y lleva detrás 6 cifras del hash del nombre entero:
// cortado a secas, customer-portal-backend-staging y …-production daban el
// mismo proyecto, y por tanto los mismos volúmenes (down -v de uno borraba
// los del otro).
func nombreDNS(s string) string {
	n, _ := nombreDNSCortado(s)
	return n
}

// nombreDNSViejo es el nombre que un kling anterior daba a s: cortado a
// maxNombreDNS sin más. Solo para encontrar un proyecto levantado con él.
func nombreDNSViejo(s string) string {
	s = strings.Trim(reDNSNodo.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > maxNombreDNS {
		s = strings.Trim(s[:maxNombreDNS], "-")
	}
	return s
}

// nombreDNSCortado es nombreDNS, y dice si hubo que cortarlo.
func nombreDNSCortado(s string) (string, bool) {
	s = reDNSNodo.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if len(s) <= maxNombreDNS {
		return s, false
	}
	h := sha256.Sum256([]byte(s))
	return strings.Trim(s[:maxNombreDNS-7], "-") + "-" + hex.EncodeToString(h[:3]), true
}

func nombreVolumen(s string) string {
	s = strings.ToLower(s)
	return regexp.MustCompile(`[^a-z0-9._-]+`).ReplaceAllString(s, "-")
}

func imagenBase(ref string) string {
	if i := strings.LastIndex(ref, "/"); i >= 0 {
		ref = ref[i+1:]
	}
	if i := strings.IndexAny(ref, ":@"); i >= 0 {
		ref = ref[:i]
	}
	return ref
}

// memoriaMiB lee 512m, 1g, 256mb, 1073741824.
func memoriaMiB(s, donde string, avisa func(string, ...any)) int {
	m := regexp.MustCompile(`^(?i)(\d+(?:\.\d+)?)\s*([kmg]?)b?$`).FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		avisa("%s: %q is not a size", donde, s)
		return 0
	}
	f, _ := strconv.ParseFloat(m[1], 64)
	switch strings.ToLower(m[2]) {
	case "k":
		f /= 1024
	case "":
		f /= 1 << 20
	case "g":
		f *= 1024
	}
	return int(math.Ceil(f))
}

// argvCompose: command/entrypoint como lista o como cadena (se parte como un
// shell sencillo: espacios y comillas).
func argvCompose(v any) []string {
	switch x := v.(type) {
	case []any:
		out := make([]string, len(x))
		for i, a := range x {
			out[i] = fmt.Sprint(a)
		}
		return out
	case string:
		var out []string
		var cur strings.Builder
		var q rune
		has := false
		for _, r := range x {
			switch {
			case q != 0:
				if r == q {
					q = 0
				} else {
					cur.WriteRune(r)
				}
			case r == '"' || r == '\'':
				q, has = r, true
			case r == ' ' || r == '\t' || r == '\n':
				// El salto separa como el espacio (un command: > termina en \n).
				if has || cur.Len() > 0 {
					out = append(out, cur.String())
					cur.Reset()
					has = false
				}
			default:
				cur.WriteRune(r)
			}
		}
		if has || cur.Len() > 0 {
			out = append(out, cur.String())
		}
		return out
	}
	return nil
}

var reSh = lazyre.New(`^[A-Za-z0-9_@%+=:,./-]+$`)

func comillaSh(s string) string {
	if reSh.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// yq escribe un escalar YAML: plano si es seguro, entre comillas si no.
func yq(s string) string {
	if s != "" && regexp.MustCompile(`^[A-Za-z0-9_./-]+$`).MatchString(s) {
		if _, esTexto := escalarPlano(s).(string); esTexto {
			return s
		}
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func clavesOrd[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func slicesHas(l []int, x int) bool {
	for _, v := range l {
		if v == x {
			return true
		}
	}
	return false
}

// graphFromCompose es `kling graph from-compose`.
func graphFromCompose(args []string) error {
	fs := flag.NewFlagSet("graph from-compose", flag.ContinueOnError)
	out := fs.String("o", "", "write the graph here (default: stdout)")
	name := fs.String("name", "", "graph name (default: name: of the file, or the directory's)")
	pre := fs.String("script", "", "also write the commands to run before graph up (volume create, image import) as a shell script")
	_ = parseFlags(fs, reorderFor(fs, args))
	if fs.NArg() != 1 {
		return errUso("usage: kling graph from-compose <compose.yaml> [-o graph.yaml] [-name N] [-script setup.sh]")
	}
	path := fs.Arg(0)
	datos, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	abs, _ := filepath.Abs(path)
	proyecto := *name
	if proyecto == "" {
		proyecto = filepath.Base(filepath.Dir(abs))
	}
	lookup, err := conDotEnv(filepath.Dir(abs), os.LookupEnv)
	if err != nil {
		return err
	}
	t, err := traducirCompose(datos, proyecto, *name != "", lookup)
	if t != nil {
		for _, a := range t.Avisos {
			fmt.Fprintln(os.Stderr, a)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	if *pre != "" {
		sh := "#!/bin/sh\nset -e\n" + strings.Join(t.Antes, "\n") + "\n"
		if err := os.WriteFile(*pre, []byte(sh), 0o755); err != nil {
			return err
		}
	}
	if *out == "" {
		_, err = fmt.Print(t.Grafo)
		return err
	}
	if err := os.WriteFile(*out, []byte(t.Grafo), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d warnings); run its header commands, then: kling graph up %s\n", *out, len(t.Avisos), *out)
	return nil
}
