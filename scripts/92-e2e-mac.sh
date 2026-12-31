#!/usr/bin/env bash
# Prueba de extremo a extremo del backend nativo de macOS (kling-vz) en ESTE Mac.
#
# 90-e2e.sh habla con un daemon Linux; esta levanta su propio daemon local con
# el backend vz, en una raíz de usarse y tirarse, y recorre lo que solo se ve
# con núcleo y ayudante juntos: arranque, exec, cp, shell, congelar y
# descongelar, snapshots dorados y sus réplicas por reenvío de loopback, el
# proxy al invitado, sandboxes, squeeze, resize, egress, MMDS, proxy de
# credenciales, kling db (con attach), grafos con aristas link y credential,
# reinicio del
# daemon con máquinas vivas, un kling-vz muerto de un SIGKILL, y al final una
# ráfaga corta con la compuerta de arranque. Termina comprobando que no queda
# ningún proceso ni enlace de la prueba.
#
#   KLING=./kling ./92-e2e-mac.sh                       imágenes ya en $ROOT/images
#   FROM=ssh://juan@lab-arm64 ./92-e2e-mac.sh           las copia de un daemon Linux arm64
#   IMAGES_DIR=/ruta ./92-e2e-mac.sh                    las clona (cp -c) de un directorio
#   KEEP=1 ./92-e2e-mac.sh                              no limpia (para inspeccionar)
#   VMM=hv ./92-e2e-mac.sh                              contra kling-hv (Hypervisor.framework)
#   scripts/e2e-mac-release.sh                          todo para el paso 3c de releases.md
#
# Sin FROM ni IMAGES_DIR la prueba se basta sola en un Mac pelado: el núcleo
# (vmlinux) lo clona con cp -c del kindling instalado (KLING_E2E_DATA, por
# defecto ~/Library/Application Support/kindling/images, solo se lee) y la
# imagen la construye con el constructor debian, sin root, en el daemon de la
# prueba: e2e-tools, de scripts/e2e-tools.spec.json (python3 y wget sobre
# trixie, con su lock: no baja índices). Se guarda en KLING_E2E_CACHE (por
# defecto ~/.cache/kling-e2e) y solo se rehace si cambian el spec o el agente.
# El agente del invitado es KLING_GUEST_AGENT, el kling-guest junto a KLING o,
# si no hay, uno compilado aquí con go.
#
# Variables: VMM (vz o hv, el backend; su kling-vz o kling-hv va junto a KLING),
# KLING (binario; el VMM junto a él o KLING_VMM), ROOT (por defecto
# una ruta a propósito más larga que sun_path), SOCK, IMG (imagen con agente de
# invitado: toolchain si FROM, IMAGES_DIR o $ROOT/images la traen; si no,
# e2e-tools), BRIDGE_IMG (imagen con puente MCP en 8080,
# por defecto fetch; si falta se salta), MEM (MiB por máquina, 256), BURST (10),
# las KLING_E2E_PG_* de la sección 6e (proxy de Postgres; sin ellas se salta) y
# las de la 6f (kling db: KLING_DB, KLING_E2E_DB_GOLDEN, KLING_E2E_DB_SEED_MB; sin
# Go ni red se salta, y lo dice) y las KLING_E2E_DB_GOLDEN* de 6h (la arista
# credential; si 6f construyó su golden, lo usa). KLING_E2E_LOGS (un directorio):
# si la prueba falla, ahí van el log del daemon y la consola de cada máquina
# antes de que la limpieza los borre. KLING_E2E_STRICT=1 (lo ponen
# e2e-mac-release.sh y e2e-mac.yml): una parte saltada hace fallar la pasada.
#
# La salida va en inglés, como el resto de lo que ve el usuario. Un fallo no
# aborta el resto: saber que fallan tres cosas relacionadas vale más que
# enterarse de una.
set -uo pipefail

KLING="${KLING:-kling}"
case "$KLING" in */*) KLING="$(cd "$(dirname "$KLING")" && pwd)/$(basename "$KLING")";; esac
TMPBASE="${TMPDIR:-/tmp}"; TMPBASE="${TMPBASE%/}"
ROOT="${ROOT:-$TMPBASE/kling-e2e-mac/Library/Application Support/kindling-e2e-a-deliberately-long-root}"
SOCK="${SOCK:-/tmp/kling-e2e-$(id -u).sock}"
IMG="${IMG:-}"   # vacío: se decide en el paso 0 (toolchain o e2e-tools)
BRIDGE_IMG="${BRIDGE_IMG:-fetch}"
MEM="${MEM:-256}"
BURST="${BURST:-10}"
KEEP="${KEEP:-0}"
FROM="${FROM:-}"
IMAGES_DIR="${IMAGES_DIR:-}"
LOG="${LOG:-$TMPBASE/kling-e2e-mac/daemon.log}"
P="${E2E_PREFIX:-e2e-$$}"   # prefijo de todo lo que crea la prueba
VMM="${VMM:-vz}"
case "$VMM" in vz|hv) ;; *) echo "VMM must be vz or hv" >&2; exit 2;; esac
VMMB="kling-$VMM"
# El backend lo elige el entorno del daemon (la configuración está vacía).
export KLING_VMM="$VMM"

export KLING_HOST="unix://$SOCK"
# Que la configuración del usuario (defaults.mem_mib, defaults.ttl_seconds, el
# contexto activo...) no cambie lo que se mide: una configuración vacía.
export KLING_CONFIG="${TMPBASE}/kling-e2e-mac-config-$$.json"
export KLING_MAX_PARALLEL_BOOT="${KLING_MAX_PARALLEL_BOOT:-4}"
# El daemon no arranca máquinas con menos de 16 GiB libres en el Mac; la prueba
# entera cabe en unos 2 GiB y se corre en Macs de trabajo con el disco justo.
export KLING_MIN_FREE_DISK_MIB="${KLING_MIN_FREE_DISK_MIB:-4096}"
HERE="$(cd "$(dirname "$0")" && pwd)"
KLING_E2E_DATA="${KLING_E2E_DATA:-$HOME/Library/Application Support/kindling/images}"
KLING_E2E_CACHE="${KLING_E2E_CACHE:-$HOME/.cache/kling-e2e}"
E2E_SPEC="$HERE/e2e-tools.spec.json"
# Carpetas compartidas vivas: el daemon de la prueba solo sirve las de aquí.
SHARES="$TMPBASE/kling-e2e-mac/shares-$$"
export KLING_SHARE_ROOTS="$SHARES"

pass=0; fail=0; skipped=0
ok()   { printf "  \033[32mok\033[0m    %s\n" "$1"; pass=$((pass+1)); }
bad()  { printf "  \033[31mFAIL\033[0m  %s\n        expected: %s\n        got:      %s\n" "$1" "$2" "$3"; fail=$((fail+1)); }
# skip: una parte que no se probó y cuenta (el resumen la dice, y con
# KLING_E2E_STRICT=1, el camino de la release, la pasada falla). opcional: lo
# que necesita algo que ese camino no da (un Postgres externo, la imagen del
# puente MCP de FROM); se dice y no cuenta.
skip()     { printf "  \033[33mskip\033[0m  %s\n" "$1"; skipped=$((skipped+1)); }
opcional() { printf "  \033[33mskip\033[0m  %s (optional, not counted)\n" "$1"; }
step() { printf "\n\033[1m%s\033[0m\n" "$1"; }
info() { printf "        %s\n" "$1"; }

# contiene busca una subcadena SIN tuberías: `cmd | grep -q` con pipefail da
# falso negativo (grep cierra, el productor muere de SIGPIPE), y `cmd | … ||
# echo x` imprime dos veces. Por eso todo se captura en variables.
contiene() { case "$1" in *"$2"*) return 0;; *) return 1;; esac; }
now_ms() { perl -MTime::HiRes=time -e 'printf "%d\n", time*1000'; }
k() { "$KLING" "$@"; }
api() { curl -s -m 30 --unix-socket "$SOCK" "$@"; }

need() { command -v "$1" >/dev/null || { echo "missing $1" >&2; exit 1; }; }
need "$KLING"; need curl; need python3; need perl; need script

# rechazo_clave: la salida de psql es un rechazo de la CLAVE (28P01, del servidor
# o del proxy). "Esta clave no entra" se daba por bueno con cualquier fallo (host
# inalcanzable, psql roto) y no podía fallar; ver 90-e2e.sh.
rechazo_clave() { contiene "$1" "password authentication failed" || contiene "$1" "refused the credential"; }
[ "$(uname -s)" = Darwin ] || { echo "this test is for macOS (backend vz); on Linux use 90-e2e.sh" >&2; exit 1; }

# jq de pobre: evalúa una expresión de Python sobre el JSON de stdin (d).
pyj() { python3 -c "import json,sys
try: d=json.load(sys.stdin)
except Exception: d=None
print($1)"; }
machine_field() { k ps -a -json 2>/dev/null | pyj "next((str(m.get('$2','')) for m in (d or []) if m['name']=='$1'), '')"; }
footprint() { api http://k/procstats | pyj "next((m['pss_mib'] for m in d['machines'] if m['name']=='$1'), 0)"; }
total_fp() { api http://k/procstats | pyj "d['total_pss_mib']"; }
apple_vms() { pgrep -f com.apple.Virtualization.VirtualMachine | wc -l | tr -d ' '; }
# Por el socket bajo $ROOT, no por el nombre del binario: KLING_VMM puede
# llamarse de otra forma.
our_vmms() { pgrep -f -- "--api-sock $ROOT/" | wc -l | tr -d ' '; }
our_links() {
  local n=0 l
  for l in /tmp/kling-"$(id -u)"/*.sock; do
    [ -L "$l" ] || continue
    case "$(readlink "$l")" in "$ROOT"/*) n=$((n+1));; esac
  done
  echo $n
}
# vivos <pids...>: si alguno sigue corriendo. No vale `wait` a secas ni
# `jobs`: el daemon también es un trabajo en segundo plano de este shell.
vivos() { local p; for p in "$@"; do kill -0 "$p" 2>/dev/null && return 0; done; return 1; }
pctl() { # pctl <p> <números...>: percentil por el método del rango más cercano
  local p=$1; shift
  printf '%s\n' "$@" | sort -n | awk -v p="$p" '{a[NR]=$1} END {i=int((p/100)*NR+0.999); if(i<1)i=1; print a[i]}'
}

DPID=""
start_daemon() {
  mkdir -p "$(dirname "$LOG")"
  "$KLING" daemon -root "$ROOT" -socket "$SOCK" >>"$LOG" 2>&1 &
  DPID=$!
  local i
  for i in $(seq 1 50); do
    k status -v >/dev/null 2>&1 && return 0
    kill -0 "$DPID" 2>/dev/null || break
    sleep 0.2
  done
  return 1
}
stop_daemon() {
  [ -n "$DPID" ] || return 0
  kill -TERM "$DPID" 2>/dev/null
  local i; for i in $(seq 1 50); do kill -0 "$DPID" 2>/dev/null || break; sleep 0.2; done
  DPID=""
}

# guardar_logs copia en KLING_E2E_LOGS el log del daemon, `ps -a` y la consola
# de cada máquina que quede (las copias de un fork deshecho ya no están: su
# muerte la cuenta el log del daemon).
guardar_logs() {
  [ -n "${KLING_E2E_LOGS:-}" ] || return 0
  mkdir -p "$KLING_E2E_LOGS/machines" || return 0
  [ -f "$LOG" ] && cp "$LOG" "$KLING_E2E_LOGS/daemon.log"
  [ -n "$DPID" ] && k ps -a > "$KLING_E2E_LOGS/ps.txt" 2>&1
  local f
  for f in "$ROOT"/machines/*/firecracker.log; do
    [ -f "$f" ] && cp "$f" "$KLING_E2E_LOGS/machines/$(basename "$(dirname "$f")").log"
  done
  echo "logs kept in $KLING_E2E_LOGS"
}

cleanup() {
  local rc=$?
  { [ "$rc" != 0 ] || [ "$fail" -gt 0 ]; } && guardar_logs
  if [ "$KEEP" = "1" ]; then echo; echo "KEEP=1: not cleaning up. Daemon pid $DPID, root $ROOT"; return; fi
  echo; echo "cleaning up..."
  if [ -n "$DPID" ]; then
    for m in $(k ps -a -q 2>/dev/null); do k rm "$m" >/dev/null 2>&1; done
    for g in $(k graph ls -q 2>/dev/null); do k graph rm -f "$g" >/dev/null 2>&1; done
    for s in $(k snapshots 2>/dev/null | awk -v p="$P" 'index($1,p)==1 {print $1}'); do k template rm "$s" >/dev/null 2>&1; done
  fi
  stop_daemon
  pkill -KILL -f "$VMMB --api-sock $ROOT/" 2>/dev/null
  rm -f "$KLING_CONFIG"
  rm -rf "$SHARES" "${DBSTAGE:-}" "${GTMP:-}"
  rmdir "$(dirname "$SHARES")" 2>/dev/null
}
trap cleanup EXIT

APPLE_BEFORE=$(apple_vms)

# agente_invitado deja en $ROOT/lib/kling-guest el agente (Linux arm64) que meten
# los constructores debian y oci: KLING_GUEST_AGENT, el kling-guest junto a
# KLING o uno compilado aquí con go, sellado con la versión de KLING. Nunca el
# del kindling instalado: sería el de otra versión.
agente_invitado() {
  local a="${KLING_GUEST_AGENT:-}" v
  mkdir -p "$ROOT/lib"
  if [ -z "$a" ]; then
    case "$KLING" in */*) [ -f "$(dirname "$KLING")/kling-guest" ] && a="$(dirname "$KLING")/kling-guest";; esac
  fi
  if [ -n "$a" ]; then
    contiene "$(file -b "$a" 2>&1)" "ELF 64-bit LSB executable, ARM aarch64" \
      || { echo "$a is not a linux/arm64 kling-guest" >&2; return 1; }
    cp "$a" "$ROOT/lib/kling-guest"; return
  fi
  command -v go >/dev/null && [ -d "$HERE/../cmd/kling-guest" ] \
    || { echo "no guest agent: set KLING_GUEST_AGENT, put kling-guest next to $KLING, or install go" >&2; return 1; }
  v=$("$KLING" version 2>/dev/null | awk 'NR==1{print $2}')
  (cd "$HERE/.." && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
    -ldflags "-s -w -X main.Version=${v:-dev}" -o "$ROOT/lib/kling-guest" ./cmd/kling-guest)
}
# La caché de e2e-tools: la imagen (capa y base, con sus recetas) y, aparte,
# lo que el constructor bajó (los .deb y la base de Debian), para que una imagen
# rehecha porque cambió el agente no vuelva a bajar nada. La clave es el spec
# más el agente que lleva dentro.
E2E_FILES="e2e-tools.layer.ext4 e2e-tools.recipe.json e2e-tools-base.ext4 e2e-tools-base.recipe.json"
e2e_clave() { cat "$E2E_SPEC" "$ROOT/lib/kling-guest" | shasum -a 256 | awk '{print $1}'; }
e2e_de_cache() {
  local c="$KLING_E2E_CACHE/images" f
  [ -f "$c/e2e-tools.key" ] && [ "$(cat "$c/e2e-tools.key")" = "$1" ] || return 1
  for f in $E2E_FILES; do [ -f "$c/$f" ] || return 1; done
  for f in $E2E_FILES; do rm -f "$ROOT/images/$f"; cp -c "$c/$f" "$ROOT/images/$f" || return 1; done
}
e2e_a_cache() {
  local c="$KLING_E2E_CACHE/images" f
  mkdir -p "$c" "$KLING_E2E_CACHE/builder" && rm -f "$c/e2e-tools.key" || return 1
  for f in $E2E_FILES; do
    cp -c "$ROOT/images/$f" "$c/$f.tmp" && mv -f "$c/$f.tmp" "$c/$f" || return 1
  done
  [ -d "$ROOT/cache" ] && cp -cR "$ROOT/cache/." "$KLING_E2E_CACHE/builder/"
  echo "$1" > "$c/e2e-tools.key"
}

# ── 0. imágenes y daemon ──────────────────────────────────────────────────────
step "0. Setup"
mkdir -p "$ROOT/images"
info "root: $ROOT (${#ROOT} bytes; machine sockets go past the 104 of sun_path)"
if [ -n "$IMAGES_DIR" ]; then
  for f in "$IMAGES_DIR"/vmlinux "$IMAGES_DIR"/min.ext4 "$IMAGES_DIR"/*.layer.ext4 "$IMAGES_DIR"/*.recipe.json; do
    [ -f "$f" ] && [ ! -f "$ROOT/images/$(basename "$f")" ] && cp -c "$f" "$ROOT/images/"
  done
fi
# El núcleo, si nadie lo ha traído: un clon (cp -c) del kindling instalado, que
# solo se lee.
if [ ! -f "$ROOT/images/vmlinux" ]; then
  if [ -f "$KLING_E2E_DATA/vmlinux" ] && cp -c "$KLING_E2E_DATA/vmlinux" "$ROOT/images/vmlinux"; then
    info "vmlinux cloned from $KLING_E2E_DATA"
  else
    echo "no vmlinux: set IMAGES_DIR, FROM or KLING_E2E_DATA (a directory with vmlinux)" >&2; exit 1
  fi
fi
if [ -z "$IMG" ]; then
  if [ -n "$FROM" ] || [ -f "$ROOT/images/toolchain.layer.ext4" ] || [ -f "$ROOT/images/toolchain.ext4" ]; then IMG=toolchain; else IMG=e2e-tools; fi
fi
E2E_BUILD=""
if [ "$IMG" = e2e-tools ] && [ -z "$FROM" ]; then
  agente_invitado || { echo "e2e-tools needs a linux/arm64 guest agent" >&2; exit 1; }
  E2E_KEY=$(e2e_clave)
  if e2e_de_cache "$E2E_KEY"; then
    info "image e2e-tools from the cache in $KLING_E2E_CACHE (key ${E2E_KEY:0:12})"
  else
    E2E_BUILD=1
    # Lo que bajaron construcciones anteriores, para no bajarlo otra vez.
    [ -d "$KLING_E2E_CACHE/builder" ] && mkdir -p "$ROOT/cache" && cp -cR "$KLING_E2E_CACHE/builder/." "$ROOT/cache/"
  fi
fi
if pgrep -f "kling daemon -root $ROOT" >/dev/null; then
  echo "a daemon is already running on $ROOT; stop it first" >&2; exit 1
fi
if start_daemon; then ok "daemon started (pid $DPID, log $LOG)"; else echo "daemon did not start; see $LOG" >&2; tail -5 "$LOG" >&2; exit 1; fi
if [ -n "$FROM" ]; then
  for i in "$IMG" "$BRIDGE_IMG"; do
    out=$(k image copy "$i" -from "$FROM" 2>&1) && ok "images copy $i from $FROM" || bad "images copy $i" "copied" "$out"
  done
fi
if [ -n "$E2E_BUILD" ]; then
  t0=$(now_ms)
  if out=$(k image build e2e-tools -builder debian -spec "$E2E_SPEC" 2>&1); then
    ok "image e2e-tools built with the debian builder ($(( ($(now_ms)-t0)/1000 )) s)"
    e2e_a_cache "$E2E_KEY" && info "cached in $KLING_E2E_CACHE (key ${E2E_KEY:0:12})" || info "could not cache it in $KLING_E2E_CACHE"
  else
    echo "could not build e2e-tools (the debian builder needs network the first time):" >&2
    printf '%s\n' "$out" | tail -5 >&2; exit 1
  fi
fi
imgs=$(k image ls 2>&1)
contiene "$imgs" "$IMG " || { echo "image $IMG is not in $ROOT/images; set FROM or IMAGES_DIR" >&2; exit 1; }
info "guest image: $IMG"
HAVE_BRIDGE=0; contiene "$imgs" "$BRIDGE_IMG " && HAVE_BRIDGE=1

# Un segundo daemon sobre la misma raíz tiene que negarse: si no, cada uno
# mata los VMM del otro como huérfanos.
out=$("$KLING" daemon -root "$ROOT" -socket "$SOCK.2" 2>&1); rc=$?
[ $rc -ne 0 ] && contiene "$out" "already running" && ok "a second daemon on the same root is refused" \
  || bad "second daemon" "refused (already running)" "rc=$rc $out"
rm -f "$SOCK.2"

# ── 1. diagnóstico ────────────────────────────────────────────────────────────
step "1. kling up / info"
out=$(KLING_ROOT="$ROOT" k up -check 2>&1); rc=$?
contiene "$out" "local runtime on macOS ($VMM)" && ok "up -check diagnoses the Mac (rc=$rc)" || bad "up -check" "macOS ($VMM) diagnosis" "$out"
contiene "$out" "✓ $VMMB" && contiene "$out" "✓ $VMM entitlement" && ok "up -check finds $VMMB, signed" \
  || bad "up -check $VMMB" "✓ $VMMB and ✓ $VMM entitlement" "$out"
out=$(k status -v 2>&1)
be=$(printf '%s' "$out" | tr -s ' ' | grep '^backend:' || true)
contiene "$be" "$VMM" && ok "info: $be" || bad "info backend" "backend: $VMM" "$out"

# ── 2. ciclo de vida ──────────────────────────────────────────────────────────
step "2. run, exec, cp, shell, logs, freeze, thaw"
M="$P-m"
t0=$(now_ms); out=$(k run -name "$M" -image "$IMG" -mem "$MEM" -allow-exec -label kling.ports=9000 2>&1); rc=$?
if [ $rc -eq 0 ] && contiene "$out" "booted cold"; then
  vmm_ms=$(printf '%s' "$out" | grep -o '[0-9]* ms' | head -1)
  # Hasta que el agente contesta: es lo que espera el usuario de verdad.
  out=$(k exec "$M" -- true 2>&1); t1=$(now_ms)
  COLD_MS=$((t1-t0))
  ok "cold boot: VMM $vmm_ms, agent answering after $COLD_MS ms"
else
  bad "run" "booted cold" "$out"; COLD_MS=-1
fi
out=$(k exec "$M" -- sh -c 'echo out; echo err >&2; exit 3' 2>"$TMPBASE/e2e-err.$$"); rc=$?
err=$(cat "$TMPBASE/e2e-err.$$"); rm -f "$TMPBASE/e2e-err.$$"
[ "$out" = "out" ] && [ "$err" = "err" ] && [ $rc -eq 3 ] && ok "exec: stdout, stderr and exit code 3" \
  || bad "exec" "out / err / rc=3" "'$out' / '$err' / rc=$rc"
# Qué agente lleva la imagen: uno viejo hace que la prueba mida daemon nuevo
# con agente viejo (las mejoras de las carpetas, por ejemplo, ni se activan).
GUEST_V=$(k exec "$M" -- /usr/local/bin/kling-guest -version 2>/dev/null | tr -d '\r')
DAEMON_V=$(k version 2>/dev/null | sed -n 's/^daemon: \([^ ]*\).*/\1/p')
info "guest agent in $IMG: ${GUEST_V:-unknown}, daemon: ${DAEMON_V:-unknown}"
# Con apk (toolchain, Alpine) el golden de 6f se hace sobre IMG; sin él
# (e2e-tools, Debian), desde la imagen de Docker de Postgres.
HAS_APK=0; [ "$(k exec "$M" -- sh -c 'command -v apk >/dev/null && echo yes' 2>/dev/null)" = yes ] && HAS_APK=1
lat=()
for i in 1 2 3 4 5 6 7 8 9 10; do
  t0=$(now_ms); k exec "$M" -- true >/dev/null 2>&1; t1=$(now_ms); lat+=($((t1-t0)))
done
EXEC_P50=$(pctl 50 "${lat[@]}")
info "exec latency (CLI round trip): p50 ${EXEC_P50} ms, max $(pctl 100 "${lat[@]}") ms"

f="$TMPBASE/e2e-cp.$$"; head -c 200000 /dev/urandom >"$f"
if k cp "$f" "$M:/tmp/blob" >/dev/null 2>&1 && k cp "$M:/tmp/blob" "$f.back" >/dev/null 2>&1 && cmp -s "$f" "$f.back"; then
  ok "cp in and out (200 KB, identical)"
else
  bad "cp" "same bytes back" "$(ls -l "$f" "$f.back" 2>&1)"
fi
rm -f "$f" "$f.back"

# La entrada llega un segundo después, como al teclear: lo escrito antes de que
# la shell del invitado esté leyendo se pierde (script manda ^D al acabar su
# entrada), siempre con dash y dos de cada tres veces con busybox.
out=$( (sleep 1; printf 'echo tty-$((6*7))\nexit 5\n') | script -q /dev/null "$KLING" shell "$M" 2>&1); rc=$?
out=$(printf '%s' "$out" | tr -d '\r')
contiene "$out" "tty-42" && [ $rc -eq 5 ] && ok "shell over a pty (script): output and exit code 5" \
  || bad "shell" "tty-42 and rc=5" "rc=$rc $(printf '%s' "$out" | tail -3)"

out=$(k logs "$M" -tail 50 2>&1)
contiene "$out" "listening on :8080" && ok "logs: guest console (agent listening)" || bad "logs" "the agent's line" "$(printf '%s' "$out" | tail -3)"

FP_RUN=$(footprint "$M")
out=$(k freeze "$M" 2>&1)
if contiene "$out" "frozen"; then FREEZE_MS=$(printf '%s' "$out" | grep -o '[0-9]* ms' | head -1); ok "freeze -> frozen ($FREEZE_MS)"; else bad "freeze" "frozen" "$out"; fi
out=$(k thaw "$M" 2>&1)
if contiene "$out" "running"; then THAW_MS=$(printf '%s' "$out" | grep -o '[0-9]* ms' | head -1); ok "thaw -> running ($THAW_MS)"; else bad "thaw" "running" "$out"; fi
out=$(k exec "$M" -- cat /tmp/blob 2>/dev/null | wc -c | tr -d ' ')
[ "$out" = "200000" ] && ok "exec after thaw sees the file written before" || bad "exec after thaw" "200000 bytes" "$out"
FP_THAW=$(footprint "$M")
# El reenvío de loopback acepta siempre; esperar un puerto tiene que mirar
# DENTRO del invitado (kling-vz /kling/probe). Nadie escucha en 9000: 504.
t0=$(now_ms); out=$(api -X POST "http://k/machines/$M/guest" -d '{"port":9000,"probe_only":true,"wait_ms":1500}' -w ' %{http_code}'); t1=$(now_ms)
contiene "$out" " 504" && [ $((t1-t0)) -ge 1400 ] && ok "probe_only waits for a port nobody listens on inside the guest, then 504" \
  || bad "probe_only" "504 after ~1.5 s" "$out after $((t1-t0)) ms"

# ── 3. snapshot dorado y réplicas ────────────────────────────────────────────
step "3. commit, 3 replicas, forwards, guest proxy"
SNAP="$P-gold"
k exec "$M" -- sh -c 'echo golden > /root/mark' >/dev/null 2>&1
out=$(k commit "$M" "$SNAP" 2>&1) && ok "commit -> $SNAP" || bad "commit" "snapshot" "$out"
pids=()
for i in 1 2 3; do
  ( t0=$(now_ms); o=$(k run -from "$SNAP" -name "$P-r$i" 2>&1); r=$?; t1=$(now_ms)
    echo "$r $((t1-t0)) $o" >"$TMPBASE/e2e-r$i.$$" ) &
  pids+=($!)
done
wait "${pids[@]}"
rlat=()
for i in 1 2 3; do
  read -r r ms rest <"$TMPBASE/e2e-r$i.$$"; rm -f "$TMPBASE/e2e-r$i.$$"
  [ "$r" = 0 ] && rlat+=("$ms") || bad "run -from (replica $i)" "instantiated" "$rest"
done
[ ${#rlat[@]} -eq 3 ] && ok "3 concurrent replicas from $SNAP: $(printf '%s ' "${rlat[@]}")ms"
RUNFROM_P50=$(pctl 50 "${rlat[@]:-0}")
addrs=""
for i in 1 2 3; do
  a=$(k ps -json | pyj "next((m.get('forwards',{}).get('8080','') for m in d if m['name']=='$P-r$i'), '')")
  addrs="$addrs $a"
  h=$(curl -s -m 5 "http://$a/healthz" 2>&1)
  [ -n "$a" ] && [ "$h" = "ok" ] && ok "replica $i reachable through its own forward $a" || bad "forward r$i" "ok from http://$a/healthz" "$h"
done
nuniq=$(printf '%s\n' $addrs | sort -u | wc -l | tr -d ' ')
[ "$nuniq" = 3 ] && ok "each replica has a distinct loopback port" || bad "forwards" "3 distinct" "$addrs"
out=$(k exec "$P-r2" -- cat /root/mark 2>&1)
[ "$out" = "golden" ] && ok "replica carries the golden state" || bad "replica state" "golden" "$out"
FP_RESTORED=$(footprint "$P-r1")

# El proxy del daemon: al agente (kling-guest) y, si hay imagen con puente, a MCP.
out=$(api -X POST "http://k/machines/$P-r1/guest" -d '{"port":8080,"path":"/healthz","method":"GET"}')
st=$(printf '%s' "$out" | pyj "d and d.get('status')")
[ "$st" = 200 ] && ok "guest proxy to the agent on 8080 (200)" || bad "guest proxy" "status 200" "$out"
out=$(api -X POST "http://k/machines/$P-r1/guest" -d '{"port":9999,"path":"/","method":"GET"}' -o /dev/null -w '%{http_code}')
[ "$out" = 403 ] && ok "guest proxy refuses an undeclared port (403)" || bad "guest proxy port" "403" "$out"
if [ $HAVE_BRIDGE = 1 ]; then
  B="$P-bridge"
  if k run -name "$B" -image "$BRIDGE_IMG" -mem 512 >/dev/null 2>&1; then
    init='{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"e2e","version":"1"}}}'
    req=$(python3 -c 'import json,sys; print(json.dumps({"port":8080,"path":"/mcp","method":"POST","body":sys.argv[1],"headers":{"Accept":"application/json, text/event-stream","Content-Type":"application/json"},"response_headers":["Mcp-Session-Id"],"wait_ms":30000}))' "$init")
    out=$(api -X POST "http://k/machines/$B/guest" -d "$req")
    sid=$(printf '%s' "$out" | pyj "d and d.get('headers',{}).get('Mcp-Session-Id','')")
    contiene "$out" "serverInfo" && [ -n "$sid" ] && ok "guest proxy to the MCP bridge of $BRIDGE_IMG: initialize, session $sid" \
      || bad "guest proxy MCP" "initialize with a session" "$out"
    k rm "$B" >/dev/null 2>&1
  else
    bad "run $BRIDGE_IMG" "running" "failed"
  fi
else
  opcional "the MCP bridge check: no image $BRIDGE_IMG (it comes with FROM)"
fi

# ── 4. sandbox ────────────────────────────────────────────────────────────────
step "4. sandbox"
t0=$(now_ms); sb=$(k sandbox create -image "$IMG" -mem "$MEM" -name "$P-sb" -q 2>&1); rc=$?; t1=$(now_ms)
if [ $rc -eq 0 ]; then
  ok "sandbox create ($((t1-t0)) ms, agent answering)"
  out=$(k exec "$P-sb" -- uname -m 2>&1); [ "$out" = aarch64 ] && ok "sandbox exec (uname -m = aarch64)" || bad "sandbox exec" "aarch64" "$out"
  out=$(k sandbox renew "$P-sb" -ttl 20m 2>&1) && ok "sandbox renew" || bad "sandbox renew" "renewed" "$out"
  out=$(k sandbox rm "$P-sb" 2>&1); ls=$(k ps -a 2>&1)
  contiene "$ls" "$P-sb" && bad "sandbox rm" "gone" "still listed" || ok "sandbox rm"
else
  bad "sandbox create" "created" "$sb"
fi

# ── 5. squeeze y resize ──────────────────────────────────────────────────────
step "5. squeeze, resize"
# En vz el globo solo devuelve memoria en una máquina restaurada: se aprieta
# una réplica. En hv las réplicas comparten las páginas del dorado (el núcleo
# no las aprieta sin -force) y cuestan pocos MiB: se aprieta una máquina en
# frío que ha ensuciado 150 MiB y los ha soltado.
SQ="$P-r1"
if [ "$VMM" = hv ]; then
  SQ="$P-sq"
  k run -name "$SQ" -image "$IMG" -mem 512 -allow-exec >/dev/null 2>&1
  # 150 MiB escritos página a página y soltados al salir: memoria sucia en el
  # host que el invitado ya tiene libre (la imagen puede no tener /dev/shm).
  k exec "$SQ" -- python3 -c 'b = bytearray(150 << 20)
for i in range(0, len(b), 4096): b[i] = 1' >/dev/null 2>&1
fi
before=$(footprint "$SQ")
out=$(k machine squeeze "$SQ" 2>&1)
sleep 4   # al desinflar, el framework repoblaba las páginas en ~3 s
FP_SQUEEZED=$(footprint "$SQ")
[ "$FP_SQUEEZED" -gt 0 ] && [ "$FP_SQUEEZED" -lt $((before * 3 / 4)) ] \
  && ok "squeeze $SQ: footprint $before -> $FP_SQUEEZED MiB, still there 4 s later" \
  || bad "squeeze" "footprint well below $before MiB and holding" "$FP_SQUEEZED MiB ($out)"
out=$(k exec "$SQ" -- echo alive 2>&1); [ "$out" = alive ] && ok "squeezed machine still answers" || bad "after squeeze" "alive" "$out"
[ "$VMM" = hv ] && k rm -f "$SQ" >/dev/null 2>&1

R="$P-rs"
if k run -name "$R" -image "$IMG" -mem 256 -mem-max 512 -allow-exec >/dev/null 2>&1; then
  sleep 3   # el globo inicial se fija cuando el driver del invitado aparece
  tot() { k exec "$R" -- sh -c 'free -m | awk "/^Mem:/ {print \$2-\$3+\$6}"' 2>/dev/null; } # total - usado + caché ≈ lo que le queda
  avail0=$(tot)
  out=$(k machine resize "$R" -mem 448 2>&1); sleep 2; avail1=$(tot)
  [ -n "$avail0" ] && [ -n "$avail1" ] && [ "$avail0" -lt 300 ] && [ "$avail1" -gt $((avail0 + 120)) ] \
    && ok "mem-max ceiling applied at boot (~$avail0 MiB usable of 512); resize 256 -> 448: ~$avail1 MiB" \
    || bad "resize" "~256 usable at boot, ~448 after" "$avail0 -> $avail1 ($out)"
  k rm "$R" >/dev/null 2>&1
else
  bad "run -mem-max" "running" "failed"
fi

# ── 6. egress y MMDS ─────────────────────────────────────────────────────────
step "6. egress, MMDS"
probe='wget -q -T 5 -O - http://example.com/ >/dev/null 2>&1 && echo NAME-OK || echo NAME-NO; wget -q -T 5 -O - http://1.1.1.1/ >/dev/null 2>&1 && echo IP-OK || echo IP-NO; wget -q -T 3 -O - http://192.168.1.1/ >/dev/null 2>&1 && echo LAN-OK || echo LAN-NO'
for e in none internet; do
  if k run -name "$P-eg-$e" -image "$IMG" -mem "$MEM" -allow-exec -egress "$e" >/dev/null 2>&1; then
    out=$(k exec -timeout 30s "$P-eg-$e" -- sh -c "$probe" 2>&1 | tr '\n' ' ')
    case "$e" in
      none) contiene "$out" "NAME-NO" && contiene "$out" "IP-NO" && contiene "$out" "LAN-NO" \
              && ok "egress none: no DNS, no IP, no LAN ($out)" || bad "egress none" "all blocked" "$out";;
      internet) contiene "$out" "NAME-OK" && contiene "$out" "LAN-NO" \
              && ok "egress internet: example.com reachable, LAN blocked ($out)" || bad "egress internet" "NAME-OK, LAN-NO" "$out";;
    esac
  else
    bad "run -egress $e" "running" "failed"
  fi
done
mm="$P-eg-none"
out=$(printf '{"secret":"s3cr3t-%s"}' "$$" | k machine secret "$mm" 2>&1)
py='import urllib.request as u
t=u.urlopen(u.Request("http://169.254.169.254/latest/api/token",method="PUT",headers={"X-metadata-token-ttl-seconds":"60"}),timeout=5).read().decode()
print(u.urlopen(u.Request("http://169.254.169.254/",headers={"X-metadata-token":t,"Accept":"application/json"}),timeout=5).read().decode())'
out=$(k exec "$mm" -- python3 -c "$py" 2>&1)
contiene "$out" "s3cr3t-$$" && ok "MMDS v2 from inside, with egress none" || bad "mmds" "the secret" "$out"
out=$(k freeze "$mm" 2>&1); contiene "$out" "cannot be frozen" && ok "a machine with MMDS secrets refuses to freeze" || bad "freeze with mmds" "refused" "$out"
k rm "$P-eg-internet" >/dev/null 2>&1

# ── 6b. carpetas compartidas ─────────────────────────────────────────────────
# La copia (un ext4 construido con el mke2fs que haya) y la viva en escritura,
# servida desde APFS por el daemon sin privilegios. Ver docs/compartir.md.
step "6b. shared folders (copy, rw)"
mkdir -p "$SHARES/rw" "$SHARES/src/sub"
echo "copied" > "$SHARES/src/a.txt"; ln -s a.txt "$SHARES/src/link"; ln -s /etc/passwd "$SHARES/src/abs"
echo "host secret" > "$SHARES/secret"; ln -s ../secret "$SHARES/rw/up"; ln -s "$SHARES/secret" "$SHARES/rw/abs"
echo one > "$SHARES/rw/host.txt"
S="$P-sh"
out=$(k run -name "$S" -image "$IMG" -mem "$MEM" -allow-exec -share "$SHARES/src:/work" -share "$SHARES/rw:/w:rw" 2>&1); rc=$?
if [ $rc -eq 0 ] && contiene "$out" "booted cold"; then
  contiene "$out" "skipped abs" && ok "copy: the absolute symlink is skipped, and said" || bad "copy skip notice" "skipped abs" "$out"
  out=$(k exec "$S" -- sh -c 'cat /work/a.txt /work/link; touch /work/x 2>&1; true' 2>&1)
  contiene "$out" "copied
copied" && contiene "$out" "Read-only" && ok "copy: contents inside, read-only" || bad "copy" "copied x2 + Read-only" "$out"
  # Un enlace del invitado que se queda dentro vale (node_modules/.bin, ver
  # internal/share/symlink.go); uno que sale de la carpeta, EPERM.
  out=$(k exec "$S" -- sh -c 'cat /w/host.txt; cd /w && echo g > g && mkdir -p d/e && mv g d/e/g2 && echo more >> d/e/g2 && ln -s d/e/g2 y && ln -s ../secret z 2>&1; cat /w/up /w/abs 2>&1; true' 2>&1)
  host=$(cat "$SHARES/rw/d/e/g2" 2>&1)
  hlink=$(readlink "$SHARES/rw/y" 2>&1)
  contiene "$out" "one" && [ "$host" = "g
more" ] && [ "$hlink" = "d/e/g2" ] && contiene "$out" "not permitted" && [ ! -L "$SHARES/rw/z" ] && ! contiene "$out" "host secret" \
    && ok "rw: both ways, rename and mkdir reach APFS; a contained symlink yes, an escaping one no; host secret unreadable" \
    || bad "rw" "one / g+more on the host / y -> d/e/g2 / not permitted / no secret" "$out // host: $host // y -> $hlink"
  echo two > "$SHARES/rw/host.txt"; sleep 1.5
  out=$(k exec "$S" -- cat /w/host.txt 2>&1)
  [ "$out" = "two" ] && ok "rw: a host edit shows up inside" || bad "host edit" "two" "$out"
  out=$(k exec -timeout 5m "$S" -- sh -c 'dd if=/dev/zero of=/w/big bs=1M count=200 conv=fsync 2>&1 | tail -1; echo 3 > /proc/sys/vm/drop_caches; dd if=/w/big of=/dev/null bs=1M 2>&1 | tail -1; rm /w/big' 2>&1)
  # busybox dice "400.0MB/s" y el dd de coreutils (Debian) "400 MB/s".
  SH_W=$(echo "$out" | sed -n 1p | grep -o '[0-9][0-9.]* *[kMG]B/s' || true); SH_R=$(echo "$out" | sed -n 2p | grep -o '[0-9][0-9.]* *[kMG]B/s' || true)
  [ -n "$SH_W" ] && [ -n "$SH_R" ] && ok "rw: sequential write $SH_W, read $SH_R" || bad "throughput" "two dd results" "$out"
  SH_SMALL=$(k exec -timeout 5m "$S" -- python3 -c '
import os, time
d="/w/small"; os.makedirs(d); N=1000
t=time.time()
for i in range(N): open(f"{d}/f{i}","w").write("x"*1024)
c=time.time()-t; t=time.time()
for i in range(N): os.stat(f"{d}/f{i}")
s=time.time()-t; t=time.time()
for i in range(N): os.unlink(f"{d}/f{i}")
u=time.time()-t
print(f"create {N/c:.0f}/s stat {N/s:.0f}/s unlink {N/u:.0f}/s")' 2>&1)
  contiene "$SH_SMALL" "create" && ok "rw: small files: $SH_SMALL" || bad "small files" "ops/s" "$SH_SMALL"
  # Congelar y descongelar con un proceso escribiendo por un fichero abierto.
  k exec "$S" -- sh -c 'setsid python3 -c "
import time
f=open(\"/w/log\",\"a\",buffering=1)
while True:
    f.write(str(time.time())+chr(10)); time.sleep(0.1)
" >/tmp/writer.err 2>&1 </dev/null &' >/dev/null 2>&1
  sleep 2
  k freeze "$S" >/dev/null 2>&1 && k thaw "$S" >/dev/null 2>&1
  n1=$(wc -l < "$SHARES/rw/log" | tr -d ' '); sleep 2; n2=$(wc -l < "$SHARES/rw/log" | tr -d ' ')
  out=$(k exec "$S" -- cat /tmp/writer.err 2>&1)
  [ "${n2:-0}" -gt "${n1:-0}" ] && [ -z "$out" ] \
    && ok "rw: freeze -> thaw keeps the mount and the open file ($n1 -> $n2 lines)" \
    || bad "freeze/thaw with a live share" "the log grows, no errors" "$n1 -> $n2 $out"
  out=$(k commit "$S" "$P-shsnap" 2>&1)
  contiene "$out" "cannot be committed" && ok "commit with shares refused" || bad "commit with shares" "refused" "$out"
else
  bad "run -share" "booted cold" "$out"
fi
k rm "$S" >/dev/null 2>&1

# ── 6c. proxy de credenciales ────────────────────────────────────────────────
# Lo mismo que la sección 7 de 90-e2e.sh, en el Mac: aquí el DNS lo sirve cada
# kling-vz en la pasarela (172.16.0.1) de su pila de red, y le pasa las
# conexiones al proxy aparte de la máquina (kling-credproxy, junto al VMM), que
# es el único que recibe la clave (docs/proxy-macos-separado.md). httpbin.org/basic-auth/<usuario>/<clave>
# contesta 200 solo si la cabecera Basic trae ESA clave: prueba que al
# proveedor le llegó la real. Necesita salida a internet desde el Mac.
step "6c. credential proxy (httpbin.org)"
CR="$P-cred"
CRED_PASS="e2e-$(python3 -c 'import secrets; print(secrets.token_hex(12))')"
# La sonda corre DENTRO del invitado, como root. Recibe la clave real solo para
# comprobar que no la ve. Una línea por comprobación.
SONDA='
import base64, json, socket, sys, time, urllib.request, urllib.error
real = sys.argv[1]
t = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/latest/api/token", method="PUT",
    headers={"X-metadata-token-ttl-seconds": "60"}), timeout=4).read().decode()
store = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/",
    headers={"X-metadata-token": t, "Accept": "application/json"}), timeout=4).read().decode()
ph = json.loads(store)["env"]["E2E_KEY"]
print("MMDS", "KEY" if real in store else "PLACEHOLDER")
print("PH", ph)
def get(url, h):
    try:
        r = urllib.request.urlopen(urllib.request.Request(url, headers=h), timeout=15); return r.status, r.read().decode()
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()
    except Exception as e:
        return 0, type(e).__name__
b64 = lambda s: base64.b64encode(s.encode()).decode()
print("DNS", socket.gethostbyname("httpbin.org"))
print("AUTH", get("http://httpbin.org/basic-auth/demo/" + real, {"Authorization": "Basic " + b64("demo:" + ph)})[0])
if len(sys.argv) > 2 and sys.argv[2] == "short":
    sys.exit(0)
st, body = get("http://httpbin.org/anything", {"Authorization": "Bearer " + ph})
print("ECHO", "KEY" if real in body else "PLACEHOLDER")
st, body = get("http://httpbin.org/anything", {"Authorization": "Basic " + b64("demo:" + ph)})
print("ECHOBASIC", "KEY" if (real in body or b64("demo:" + real) in body) else ("PLACEHOLDER" if b64("demo:" + ph) in body else "NONE"))
t0 = time.time(); st, why = get("https://httpbin.org/get", {})
print("HTTPS", st, why, int((time.time() - t0) * 1000))
s = socket.create_connection((socket.gethostbyname("httpbin.org"), 80), timeout=5)
s.sendall(b"GET / HTTP/1.1\r\nHost: evil.example.com\r\nConnection: close\r\n\r\n")
print("OTHER", s.recv(20).decode().split(" ")[1])
'
CRED_OK=0
if k run -name "$CR" -image "$IMG" -mem "$MEM" -allow-exec -egress allowlist -allow example.org >/dev/null 2>&1; then
  out=$(printf '%s' "$CRED_PASS" | k machine credential "$CR" -domain httpbin.org -env E2E_KEY 2>&1)
  contiene "$out" "placeholder" && ok "machine credential: the key goes to kling-credproxy" || bad "machine credential" "placeholder" "$out"
  CR_ID=$(machine_field "$CR" id)
  cpp=$(pgrep -f "kling-credproxy --vmm-pid [0-9]+ --dir $ROOT/machines/$CR_ID/credproxy" | head -1)
  [ -n "$cpp" ] && ok "its kling-credproxy runs (pid $cpp)" || bad "credential proxy process" "a kling-credproxy for $CR_ID" "$(pgrep -fl kling-credproxy)"
  out=$(k exec -timeout 90s "$CR" -- python3 -c "$SONDA" "$CRED_PASS" 2>&1)
  CRED_PH=$(printf '%s\n' "$out" | awk '/^PH /{print $2}')
  contiene "$out" "MMDS PLACEHOLDER" && ok "the guest only sees the placeholder" || bad "MMDS" "MMDS PLACEHOLDER" "$out"
  contiene "$out" "DNS 172.16.0.1" && ok "httpbin.org resolves to the gateway (the proxy)" || bad "DNS diversion" "DNS 172.16.0.1" "$out"
  if contiene "$out" "AUTH 200"; then ok "the provider gets the real key (httpbin basic-auth 200)"; CRED_OK=1
  else bad "substitution" "AUTH 200" "$out"; fi
  contiene "$out" "ECHO PLACEHOLDER" && ok "the echo comes back redacted" || bad "redaction" "ECHO PLACEHOLDER" "$out"
  contiene "$out" "ECHOBASIC PLACEHOLDER" && ok "the echo of a Basic header (key inside base64) is redacted too" \
    || bad "Basic redaction" "ECHOBASIC PLACEHOLDER" "$out"
  https=$(printf '%s\n' "$out" | awk '/^HTTPS /{print $2, $4}')
  case "$https" in
    "0 "*) ms=${https#0 }
           [ "$ms" -lt 2000 ] && ok "direct HTTPS to the domain, bypassing the proxy: refused in ${ms} ms" \
             || bad "proxy bypass" "a fast refusal (RST)" "blocked, but took ${ms} ms" ;;
    *) bad "proxy bypass" "HTTPS 0" "$out" ;;
  esac
  contiene "$out" "OTHER 403" && ok "the proxy refuses another domain (403)" || bad "other domain" "OTHER 403" "$out"
  # Ni el log del daemon, ni el de kling-vz, ni el del proxy deben llevar la clave.
  vlog="$ROOT/machines/$(machine_field "$CR" id)/firecracker.log"
  cplog="$ROOT/machines/$(machine_field "$CR" id)/credproxy.log"
  if [ ! -f "$vlog" ] || [ ! -f "$LOG" ] || [ ! -f "$cplog" ]; then bad "logs" "daemon, kling-vz and kling-credproxy logs to search" "missing $LOG, $vlog or $cplog"
  elif grep -qF "$CRED_PASS" "$LOG" "$vlog" "$cplog"; then bad "logs" "no key" "the key is in $LOG, $vlog or $cplog"
  else ok "the key is in none of the daemon, kling-vz and kling-credproxy logs"; fi
  # El proxy, en su perfil (kling-credproxy.sb), verifica el TLS del
  # proveedor (el AUTH 200 de arriba) y nadie del mismo usuario le pide el
  # task port: firmado con hardened runtime y sin get-task-allow.
  contiene "$(cat "$cplog" 2>/dev/null)" "confined in" && ok "kling-credproxy confined in its sandbox profile" \
    || bad "credential proxy sandbox" "confined in ..." "$(cat "$cplog" 2>/dev/null | tail -3)"
  cpbin="$(dirname "$KLING")/kling-credproxy"
  firma=$(codesign -dv "$cpbin" 2>&1); ents=$(codesign -d --entitlements - "$cpbin" 2>&1)
  if contiene "$firma" "(adhoc,runtime)" && ! contiene "$ents" "get-task-allow"; then ok "kling-credproxy: hardened runtime, no get-task-allow"
  else bad "credential proxy signature" "runtime flag and no get-task-allow" "$firma $ents"; fi
  # Y todo lo anterior con kling-vz dentro de su perfil de sandbox (TLS al
  # proveedor incluido): si no, el resultado no vale para producción.
  vzl=$(cat "$vlog" 2>/dev/null)
  contiene "$vzl" "confined: " && contiene "$vzl" "network out: true" && ok "with $VMMB confined in its sandbox profile" \
    || bad "sandbox" "confined: ... network out: true" "$(printf '%s' "$vzl" | grep -i confin)"

  # El kling-vz de una máquina descongelada es nuevo: el daemon le devuelve la
  # clave antes de cargar el estado, y los marcadores a MMDS.
  out=$(k freeze "$CR" 2>&1)
  contiene "$out" "frozen" && ok "a machine with credentials freezes (it only holds placeholders)" || bad "freeze with credentials" "frozen" "$out"
  k thaw "$CR" >/dev/null 2>&1
  out=$(k exec -timeout 90s "$CR" -- python3 -c "$SONDA" "$CRED_PASS" short 2>&1)
  ph2=$(printf '%s\n' "$out" | awk '/^PH /{print $2}')
  contiene "$out" "AUTH 200" && [ "$CRED_PH" = "$ph2" ] && ok "after freeze/thaw the credential works with the same placeholder" \
    || bad "credential after thaw" "AUTH 200, same placeholder" "$out"

  # Registro de auditoría: lo escribe cada kling-credproxy en su directorio
  # (machines/<id>/credproxy, donde kling-vz no escribe), y el daemon lo lee.
  # El freeze mata al primer kling-vz con SIGKILL y su proxy sale con él: sus
  # líneas (la primera sonda: /anything) tienen que seguir ahí, junto a las
  # del proxy nuevo. Nunca la clave, el marcador ni la query.
  out=$(k machine audit "$CR" -tail 0 -json 2>&1)
  contiene "$out" '"path":"/anything"' && contiene "$out" '"creds":["E2E_KEY"]' \
    && ok "audit: the requests from before the freeze (SIGKILLed kling-vz) are still there" \
    || bad "audit after freeze/thaw" '"path":"/anything" with "creds":["E2E_KEY"]' "$out"
  n_auth=$(printf '%s\n' "$out" | grep -c '"path":"/basic-auth/demo/:cred"')
  [ "$n_auth" -ge 2 ] && ok "audit: basic-auth before and after the thaw ($n_auth), the key in the path as :cred" \
    || bad "audit across kling-vz processes" ">= 2 /basic-auth/demo/:cred" "$n_auth: $out"
  contiene "$out" '"reason":"no_credential","denied":true' && ok "audit: the other domain is a recorded denial" \
    || bad "audit denial" '"reason":"no_credential","denied":true' "$out"
  if contiene "$out" "$CRED_PASS" || contiene "$out" "kling-cred-" || { [ -n "$CRED_PH" ] && contiene "$out" "$CRED_PH"; }; then
    bad "audit without secrets" "no key, no placeholder" "$out"
  else
    ok "audit: neither the key nor the placeholder"
  fi
  alog="$ROOT/machines/$(machine_field "$CR" id)/credproxy/credaudit.jsonl"
  perm=$(stat -f %Lp "$alog" 2>&1)
  [ "$perm" = 600 ] && ok "audit: $alog is 0600" || bad "audit file mode" 600 "$perm"
  out=$(k machine audit "$CR" -tail 5 2>&1)
  contiene "$out" "METHOD" && contiene "$out" "httpbin.org" && ok "audit: the table" || bad "audit table" "header and rows" "$out"
else
  bad "run -egress allowlist" "running" "failed"
fi
if k run -name "$CR-none" -image "$IMG" -mem "$MEM" >/dev/null 2>&1; then
  out=$(printf 'x' | k machine credential "$CR-none" -domain httpbin.org -env E2E_KEY 2>&1)
  contiene "$out" "allowlist" && ok "without -egress allowlist, credential is refused and says why" \
    || bad "credential without allowlist" "a refusal mentioning allowlist" "$out"
  k rm -f "$CR-none" >/dev/null 2>&1
fi

# ── 6e. proxy de credenciales de Postgres ────────────────────────────────────
# Lo mismo que la sección 7d de 90-e2e.sh, en el Mac, y con las mismas
# variables. El proxy lo sirve kling-vz y marca desde la pila de red del Mac:
# un -upstream 127.0.0.1:PUERTO es el loopback del Mac, donde Docker Desktop
# publica. Sin KLING_E2E_PG_URL se salta (y lo dice). Un Docker sin TLS:
#
#   docker run -d --name pge2e -p 127.0.0.1:55432:5432 -e POSTGRES_USER=kling \
#     -e POSTGRES_PASSWORD=clave-e2e -e POSTGRES_HOST_AUTH_METHOD=scram-sha-256 postgres:17
#   KLING_E2E_PG_URL=postgres://kling:clave-e2e@pg.kindling.test:5432/kling \
#   KLING_E2E_PG_UPSTREAM=127.0.0.1:55432 KLING_E2E_PG_TLS=disable ./scripts/92-e2e-mac.sh
#
# KLING_E2E_PG_CA y KLING_E2E_PG_SERVERNAME, como en 90-e2e.sh, para un
# servidor con TLS (verify-full).
step "6e. postgres credential proxy"
if [ -z "${KLING_E2E_PG_URL:-}" ]; then
  opcional "KLING_E2E_PG_URL is not set (postgres://role:password@host:port/db): no server to test"
else
  PGC="$P-pgcred"
  read -r PG_HOST PG_PORT PG_USER PG_DB < <(python3 -c '
import sys, urllib.parse
u = urllib.parse.urlsplit(sys.argv[1])
print(u.hostname, u.port or 5432, urllib.parse.unquote(u.username or ""), (u.path or "/").lstrip("/") or urllib.parse.unquote(u.username or ""))
' "$KLING_E2E_PG_URL")
  PG_PASS=$(python3 -c 'import sys, urllib.parse; print(urllib.parse.unquote(urllib.parse.urlsplit(sys.argv[1]).password or ""))' "$KLING_E2E_PG_URL")
  pg_args=()
  PG_MODO="over verified TLS"; PG_AUTH='"auth":"scram-sha-256'
  [ -n "${KLING_E2E_PG_CA:-}" ] && pg_args+=(-ca-file "$KLING_E2E_PG_CA")
  if [ -n "${KLING_E2E_PG_SERVERNAME:-}" ]; then
    pg_args+=(-tls-server-name "$KLING_E2E_PG_SERVERNAME"); PG_MODO="over TLS verified as"
  fi
  [ -n "${KLING_E2E_PG_UPSTREAM:-}" ] && pg_args+=(-upstream "$KLING_E2E_PG_UPSTREAM")
  if [ -n "${KLING_E2E_PG_TLS:-}" ]; then
    pg_args+=(-upstream-tls "$KLING_E2E_PG_TLS")
    [ "$KLING_E2E_PG_TLS" = disable ] && { PG_MODO="without TLS"; PG_AUTH='"auth":"scram-sha-256"'; }
  fi
  # Cliente mínimo del protocolo v3 dentro del invitado (la imagen no trae
  # psql): el marcador de MMDS como contraseña, una consulta, y un marcador
  # falso que debe dar 28P01.
  SONDA_PG='
import json, socket, struct, sys, urllib.request
host, port, user, db, real = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4], sys.argv[5]
t = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/latest/api/token", method="PUT",
    headers={"X-metadata-token-ttl-seconds": "60"}), timeout=4).read().decode()
store = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/",
    headers={"X-metadata-token": t, "Accept": "application/json"}), timeout=4).read().decode()
ph = json.loads(store)["env"]["PGPASSWORD"]
print("MMDS", "KEY" if real in store else "PLACEHOLDER")
def leer(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c: raise EOFError
        b += c
    return b
def msg(s):
    h = leer(s, 5); return h[:1], leer(s, struct.unpack("!I", h[1:])[0] - 4)
def conectar(pw):
    s = socket.create_connection((host, port), timeout=20)
    s.sendall(struct.pack("!II", 8, 80877103))
    ssl = leer(s, 1).decode()
    p = b"".join(k.encode() + b"\0" + v.encode() + b"\0" for k, v in (("user", user), ("database", db))) + b"\0"
    s.sendall(struct.pack("!II", 8 + len(p), 196608) + p)
    t, b = msg(s)
    if t != b"R" or b[:4] != b"\0\0\0\3": return s, ssl, "NOPASS"
    s.sendall(b"p" + struct.pack("!I", 5 + len(pw)) + pw.encode() + b"\0")
    while True:
        t, b = msg(s)
        if t == b"E":
            code = [f[1:].decode() for f in b.split(b"\0") if f[:1] == b"C"]
            return s, ssl, "ERROR " + (code[0] if code else "?")
        if t == b"Z": return s, ssl, "READY"
s, ssl, r = conectar(ph)
print("SSL", ssl)
print("LOGIN", r)
if r == "READY":
    q = b"SELECT current_user\0"
    s.sendall(b"Q" + struct.pack("!I", 4 + len(q)) + q)
    fila = ""
    while True:
        t, b = msg(s)
        if t == b"D": fila = b[6:].decode(errors="replace")
        if t in (b"Z", b"E"): break
    print("ROW", fila)
s.close()
print("FAKE", conectar("kling-cred-00000000000000000000")[2])
'
  if k run -name "$PGC" -image "$IMG" -mem "$MEM" -allow-exec -egress allowlist -allow example.org >/dev/null 2>&1; then
    out=$(printf '%s' "$PG_PASS" | k machine credential "$PGC" -type postgres -domain "$PG_HOST" -port "$PG_PORT" \
      -user "$PG_USER" -database "$PG_DB" ${pg_args[@]+"${pg_args[@]}"} -env PGPASSWORD 2>&1)
    contiene "$out" "$PG_MODO" && ok "machine credential -type postgres: the password stays in kling-vz ($PG_MODO)" \
      || bad "machine credential -type postgres" "$PG_MODO" "$out"
    # -database is mandatory (or -any-database): without it the CLI refuses before reading the key
    out=$(printf '%s' "$PG_PASS" | k machine credential "$PGC" -type postgres -domain "$PG_HOST" -port "$PG_PORT" \
      -user "$PG_USER" -env PGPASSWORD2 2>&1) && rc=0 || rc=$?
    { [ "$rc" != 0 ] && contiene "$out" "needs -database"; } && ok "machine credential -type postgres without -database: refused" \
      || bad "machine credential -type postgres without -database" "error 'needs -database'" "$out"
    out=$(k exec -timeout 90s "$PGC" -- python3 -c "$SONDA_PG" "$PG_HOST" "$PG_PORT" "$PG_USER" "$PG_DB" "$PG_PASS" 2>&1)
    contiene "$out" "MMDS PLACEHOLDER" && ok "the guest only sees the placeholder" || bad "MMDS (postgres)" "MMDS PLACEHOLDER" "$out"
    contiene "$out" "SSL N" && ok "the guest leg is plain (SSLRequest -> N)" || bad "SSLRequest" "SSL N" "$out"
    contiene "$out" "LOGIN READY" && contiene "$out" "ROW $PG_USER" \
      && ok "with the placeholder the guest logs in and queries as $PG_USER" || bad "login through the proxy" "LOGIN READY and ROW $PG_USER" "$out"
    contiene "$out" "FAKE ERROR 28P01" && ok "a fake placeholder: 28P01 without reaching the server" \
      || bad "fake placeholder" "FAKE ERROR 28P01" "$out"
    out=$(k machine audit "$PGC" -tail 0 -json 2>&1)
    contiene "$out" '"kind":"postgres"' && contiene "$out" "$PG_AUTH" \
      && ok "audit: one line per connection, authenticated with SCRAM" || bad "audit postgres" "kind postgres with $PG_AUTH" "$out"
    if [ -n "${KLING_E2E_PG_UPSTREAM:-}" ]; then
      contiene "$out" '"upstream":"' && ok "audit: the line names the upstream the proxy dialed" \
        || bad "audit postgres upstream" '"upstream":"..."' "$out"
    fi
    if contiene "$out" "$PG_PASS" || contiene "$out" "kling-cred-" || contiene "$out" "current_user"; then
      bad "audit postgres without secrets" "no password, placeholder or SQL" "$out"
    else
      ok "audit: neither the password, the placeholder nor the SQL"
    fi
    k rm -f "$PGC" >/dev/null 2>&1
  else
    bad "run -egress allowlist (postgres)" "running" "failed"
  fi
fi

# ── 6d. snapshots de volumen ─────────────────────────────────────────────────
# En APFS el snapshot es un clonefile (modo "clone"): instantáneo y sin ocupar
# nada hasta que diverge. Escribir, snapshot, cambiar, restore, leer, undo.
step "6d. volume snapshots (clonefile)"
SV="$P-sv"
if k volume create "$SV" -size 64M >/dev/null 2>&1; then
  vw() { k run -name "$SV-w" -image "$IMG" -mem "$MEM" -volume "$SV" -allow-exec >/dev/null 2>&1 &&
    k exec "$SV-w" -- sh -c "echo $1 > /data/f && sync" >/dev/null 2>&1; k rm "$SV-w" >/dev/null 2>&1; }
  vr() { k run -name "$SV-r" -image "$IMG" -mem "$MEM" -volume "$SV:/data:ro" -allow-exec >/dev/null 2>&1 &&
    k exec "$SV-r" -- cat /data/f 2>&1; k rm "$SV-r" >/dev/null 2>&1; }
  vw v1
  out=$(k volume snapshot "$SV" one 2>&1)
  contiene "$out" "(clone" && ok "snapshot on APFS is a clone" || bad "volume snapshot" "taken (clone, ...)" "$out"
  vw v2
  out=$(k volume restore -f "$SV" one 2>&1)
  contiene "$out" "restored" && ok "restore" || bad "volume restore" "restored" "$out"
  out=$(vr); [ "$out" = "v1" ] && ok "guest reads v1 after restore" || bad "restored contents" "v1" "$out"
  k volume restore -f "$SV" undo >/dev/null 2>&1
  out=$(vr); [ "$out" = "v2" ] && ok "restoring undo brings v2 back" || bad "undo" "v2" "$out"
  perms=$(stat -f '%Lp' "$ROOT/volumes/snapshots" "$ROOT/volumes/snapshots/$SV" "$ROOT/volumes/snapshots/$SV/one.ext4" | tr '\n' ' ')
  [ "$perms" = "700 700 600 " ] && ok "snapshot perms 0700/0700/0600" || bad "snapshot perms" "700 700 600" "$perms"
  out=$(k volume rm -f "$SV" 2>&1)
  contiene "$out" "-snapshots" && ok "volume rm refuses while snapshots exist" || bad "volume rm" "refusal naming -snapshots" "$out"
  k volume rm -f -snapshots "$SV" >/dev/null 2>&1
else
  skip "volume checks: volume create failed (e2fsprogs missing?)"
fi

# ── 7. reinicio del daemon y kill -9─────────────────────────────────────────
step "7. daemon restart, SIGKILL of a $VMMB"
pid_before=$(machine_field "$P-r3" pid)
stop_daemon
alive=$(our_vmms)
[ "$alive" -gt 0 ] && ok "machines outlive the daemon ($alive $VMMB running)" || bad "daemon stop" "$VMMB still running" "$alive"
start_daemon && ok "daemon restarted" || bad "daemon restart" "up" "see $LOG"
st=$(machine_field "$P-r3" state); pid_after=$(machine_field "$P-r3" pid)
out=$(k exec "$P-r3" -- cat /root/mark 2>&1)
[ "$st" = running ] && [ "$pid_before" = "$pid_after" ] && [ "$out" = golden ] \
  && ok "re-adopted after the restart (pid $pid_after) and reachable" || bad "re-adopt" "running, same pid, golden" "$st $pid_before->$pid_after '$out'"
a=$(k ps -json | pyj "next((m.get('forwards',{}).get('8080','') for m in d if m['name']=='$P-r3'), '')")
h=$(curl -s -m 5 "http://$a/healthz" 2>&1); [ "$h" = ok ] && ok "its forward $a still works" || bad "forward after restart" ok "$h"

# La máquina con credenciales siguió viva con su kling-vz: la clave también.
if [ "$CRED_OK" = 1 ]; then
  out=$(k exec -timeout 90s "$CR" -- python3 -c "$SONDA" "$CRED_PASS" short 2>&1)
  contiene "$out" "AUTH 200" && ok "after the daemon restart the credential still works" \
    || bad "credential after daemon restart" "AUTH 200" "$out"
  # El registro también: el daemon nuevo lo lee, y el kling-vz (el mismo de
  # antes del reinicio) sigue escribiendo en él.
  out=$(k machine audit "$CR" -tail 0 -json 2>&1)
  n_auth=$(printf '%s\n' "$out" | grep -c '"path":"/basic-auth/demo/:cred"')
  [ "$n_auth" -ge 3 ] && contiene "$out" '"path":"/anything"' \
    && ok "audit after the daemon restart: old lines kept, the new request added ($n_auth basic-auth)" \
    || bad "audit after daemon restart" ">= 3 /basic-auth/demo/:cred and /anything" "$n_auth: $out"
fi
k rm -f "$CR" >/dev/null 2>&1

vm_before=$(apple_vms)
victim=$(machine_field "$P-r2" pid)
kill -9 "$victim" 2>/dev/null
st=""
for i in $(seq 1 30); do st=$(machine_field "$P-r2" state); [ "$st" = failed ] && break; sleep 1; done
[ "$st" = failed ] && ok "kill -9 of its $VMMB: marked failed after ~${i} s" || bad "kill -9" "failed" "$st"
sleep 1
vm_after=$(apple_vms)
if [ "$VMM" = vz ]; then
  [ "$vm_after" -eq $((vm_before - 1)) ] && ok "its Apple VM process went with it ($vm_before -> $vm_after)" \
    || bad "Apple VM helper" "$((vm_before - 1))" "$vm_after"
fi

# ── 8. ráfaga ────────────────────────────────────────────────────────────────
step "8. stress: burst of $BURST runs from the snapshot"
# Se deja sitio: lo de antes se borra y se mide lo libre.
for m in $(k ps -a -q 2>/dev/null); do k rm "$m" >/dev/null 2>&1; done
sleep 2
avail_before=$(api http://k/procstats | pyj "d['available_mib']")
t0=$(now_ms); pids=()
for i in $(seq 1 "$BURST"); do
  ( a=$(now_ms); o=$(k run -from "$SNAP" -name "$P-b$i" 2>&1); r=$?; b=$(now_ms)
    echo "$r $((b-a)) $o" >"$TMPBASE/e2e-b$i.$$" ) &
  pids+=($!)
done
peak=0
while vivos "${pids[@]}"; do tf=$(total_fp); [ "${tf:-0}" -gt $peak ] && peak=$tf; sleep 0.3; done
wait "${pids[@]}"; t1=$(now_ms)
blat=(); bfail=0
for i in $(seq 1 "$BURST"); do
  read -r r ms rest <"$TMPBASE/e2e-b$i.$$"; rm -f "$TMPBASE/e2e-b$i.$$"
  if [ "$r" = 0 ]; then blat+=("$ms"); else bfail=$((bfail+1)); info "b$i: $rest"; fi
done
tf=$(total_fp); [ "${tf:-0}" -gt $peak ] && peak=$tf
[ $bfail -eq 0 ] && ok "$BURST/$BURST started through the launch gate (KLING_MAX_PARALLEL_BOOT=$KLING_MAX_PARALLEL_BOOT) in $((t1-t0)) ms" \
  || bad "burst" "$BURST started" "$bfail failed"
BURST_P50=$(pctl 50 "${blat[@]:-0}"); BURST_P95=$(pctl 95 "${blat[@]:-0}")
info "run -from latency: p50 $BURST_P50 ms, p95 $BURST_P95 ms"
nok=0
for i in $(seq 1 "$BURST"); do out=$(k exec "$P-b$i" -- cat /root/mark 2>&1); [ "$out" = golden ] && nok=$((nok+1)); done
[ $nok -eq "$BURST" ] && ok "all $BURST answer exec" || bad "burst exec" "$BURST" "$nok"

pids=()
for i in $(seq 1 "$BURST"); do k freeze "$P-b$i" >/dev/null 2>&1 & pids+=($!); done
wait "${pids[@]}"
tl=(); pids=()
for i in $(seq 1 "$BURST"); do
  ( a=$(now_ms); o=$(k thaw "$P-b$i" 2>&1); r=$?; b=$(now_ms); echo "$r $((b-a)) $o" >"$TMPBASE/e2e-t$i.$$" ) &
  pids+=($!)
done
while vivos "${pids[@]}"; do tf=$(total_fp); [ "${tf:-0}" -gt $peak ] && peak=$tf; sleep 0.3; done
wait "${pids[@]}"; tfail=0
for i in $(seq 1 "$BURST"); do
  read -r r ms rest <"$TMPBASE/e2e-t$i.$$"; rm -f "$TMPBASE/e2e-t$i.$$"
  [ "$r" = 0 ] && tl+=("$ms") || { tfail=$((tfail+1)); info "t$i: $rest"; }
done
[ $tfail -eq 0 ] && ok "$BURST concurrent thaws: p50 $(pctl 50 "${tl[@]:-0}") ms, p95 $(pctl 95 "${tl[@]:-0}") ms" \
  || bad "thaws" "$BURST thawed" "$tfail failed"
info "peak footprint of the burst: $peak MiB for $BURST microVMs (a restore materializes all of its memory)"
pids=()
for m in $(k ps -a -q 2>/dev/null); do k rm "$m" >/dev/null 2>&1 & pids+=($!); done
[ ${#pids[@]} -gt 0 ] && wait "${pids[@]}"
sleep 3
tf=$(total_fp); avail_after=$(api http://k/procstats | pyj "d['available_mib']")
[ "${tf:-1}" = 0 ] && ok "memory returned: footprint 0 MiB, host available $avail_before -> $avail_after MiB" \
  || bad "memory after cleanup" "0 MiB of microVMs" "$tf"

# ── ayudantes para 6f, 6g y 6h ───────────────────────────────────────────────
# pg_probe <máquina> <host> <env> <user> <db> [<tabla>] [hold]: un cliente mínimo
# del protocolo v3 dentro del invitado (la imagen no trae psql). Lee su marcador
# de MMDS, entra por el proxy de su kling-vz y, con tabla, cuenta sus filas.
# Con "hold" se queda con la sesión abierta y dice si se la cortan. Lo usan
# kling db attach (6f) y las aristas credential (6h).
PG_PROBE='
import json, socket, struct, sys, urllib.request
host, env, user, db, tabla, modo = sys.argv[1:7]
t = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/latest/api/token", method="PUT",
    headers={"X-metadata-token-ttl-seconds": "60"}), timeout=4).read().decode()
store = urllib.request.urlopen(urllib.request.Request("http://169.254.169.254/",
    headers={"X-metadata-token": t, "Accept": "application/json"}), timeout=4).read().decode()
ph = json.loads(store).get("env", {}).get(env, "")
print("PLACEHOLDER", "yes" if ph.startswith("kling-cred-") else "NO", flush=True)
def leer(s, n):
    b = b""
    while len(b) < n:
        c = s.recv(n - len(b))
        if not c: raise EOFError
        b += c
    return b
def msg(s):
    h = leer(s, 5); return h[:1], leer(s, struct.unpack("!I", h[1:])[0] - 4)
def codigo(b):
    return "".join(f[1:].decode() for f in b.split(b"\0") if f[:1] == b"C")
def conectar():
    s = socket.create_connection((host, 5432), timeout=20)
    p = b"".join(k.encode() + b"\0" + v.encode() + b"\0" for k, v in (("user", user), ("database", db))) + b"\0"
    s.sendall(struct.pack("!II", 8 + len(p), 196608) + p)
    t, b = msg(s)
    if t == b"E": return s, "ERROR " + codigo(b)
    if t != b"R" or b[:4] != b"\0\0\0\3": return s, "NOPASS"
    s.sendall(b"p" + struct.pack("!I", 5 + len(ph)) + ph.encode() + b"\0")
    while True:
        t, b = msg(s)
        if t == b"E": return s, "ERROR " + codigo(b)
        if t == b"Z": return s, "READY"
try:
    s, r = conectar()
except Exception as e:
    print("LOGIN DOWN", type(e).__name__, flush=True); sys.exit(0)
print("LOGIN", r, flush=True)
if r != "READY": sys.exit(0)
if tabla != "-":
    q = ("SELECT count(*) FROM %s" % tabla).encode() + b"\0"
    s.sendall(b"Q" + struct.pack("!I", 4 + len(q)) + q)
    fila = ""
    while True:
        t, b = msg(s)
        if t == b"D": fila = b[6:].decode(errors="replace")
        if t in (b"Z", b"E"): break
    print("ROWS", fila, flush=True)
if modo == "hold":
    print("HOLD", flush=True)
    s.settimeout(120)
    try:
        print("CUT" if not s.recv(1) else "DATA", flush=True)
    except socket.timeout:
        print("STILL", flush=True)
    except Exception as e:
        print("CUT", type(e).__name__, flush=True)
'
pg_probe() { k exec -timeout 150s "$1" -- python3 -c "$PG_PROBE" "$2" "$3" "$4" "$5" "${6:--}" "${7:-once}" 2>&1; }

# ghttp <máquina> <url>: GET desde dentro del invitado; gserve <máquina> <puerto>
# <dir>: un servidor HTTP en el invitado sirviendo dir (6g y 6h).
GHTTP='import sys, urllib.request
try:
    print(urllib.request.urlopen(sys.argv[1], timeout=50).read().decode().strip())
except Exception as e:
    print("FAILED", type(e).__name__, e)'
ghttp() { k exec -timeout 90s "$1" -- python3 -c "$GHTTP" "$2" 2>&1; }
gserve() { k exec "$1" -- sh -c "mkdir -p $3 && cd $3 && setsid python3 -m http.server $2 >/dev/null 2>&1 </dev/null &" >/dev/null 2>&1; }
# glisto <máquina> <puerto>: espera (hasta 15 s) a que el servidor de gserve
# escuche DENTRO de su nodo. Con un sleep fijo, la primera petición por la
# arista llegaba a veces antes que python y el broker cerraba sin respuesta; la
# petición por la arista sigue siendo un único intento.
glisto() { k exec "$1" -- python3 -c "
import socket,time,sys
for _ in range(150):
    try: socket.create_connection(('127.0.0.1',$2),0.2).close(); sys.exit(0)
    except OSError: time.sleep(0.1)
sys.exit(1)" >/dev/null 2>&1; }

# ── 6f. kling db ─────────────────────────────────────────────────────────────
# Disposable Postgres databases (ext/db). On macOS vz builds no images, so the
# golden is made HERE from a template: toolchain + apk add postgresql16 (the only
# step with internet egress), then scripts/db-golden.sh build -from. The kling-db
# plugin is KLING_DB (a binary), one already installed, or built with go from
# ext/db; it goes in a private KLING_PLUGIN_PATH, never in the user's home.
# Skipped, visibly, without the plugin (no Go) or without network.
#
#   ./scripts/92-e2e-mac.sh                     builds plugin and golden itself
#   KLING_DB=/path/kling-db ./scripts/92-e2e-mac.sh
#   KLING_E2E_DB_GOLDEN=pg ./scripts/92-e2e-mac.sh   use a golden that already exists in THIS daemon
#   KLING_E2E_DB_GOLDEN_PASSWORD=...   (optional) the template's password: proves it does NOT get into a copy
#                                      (known by itself when the golden is built here)
#   KLING_E2E_DB_SEED_MB=8             size of the synthetic seed of the golden built here
#
# On macOS the host reaches a copy only through the loopback forward
# (kling.ports), checked by peer credentials. Every kling db output goes into a
# file that is searched at the end for every password: it must find none.

step "6f. kling db"
DBSTAGE=$(mktemp -d "$TMPBASE/kling-e2e-db.XXXXXX")
DBSKIP=""
DBREALDIR="$HOME/.local/state/kling-db"
DBG="${KLING_E2E_DB_GOLDEN:-}"
DBBUILT=0

# 1. the plugin
if [ -n "${KLING_DB:-}" ]; then
  if [ -f "$KLING_DB" ] && [ -x "$KLING_DB" ]; then
    mkdir -p "$DBSTAGE/plugins" && cp "$KLING_DB" "$DBSTAGE/plugins/kling-db" && export KLING_PLUGIN_PATH="$DBSTAGE/plugins"
  else
    DBSKIP="KLING_DB=$KLING_DB is not an executable file"
  fi
elif ! k db --help >/dev/null 2>&1; then
  if command -v go >/dev/null && [ -d "$HERE/../ext/db/cmd/kling-db" ]; then
    mkdir -p "$DBSTAGE/plugins"
    if gout=$(cd "$HERE/../ext/db" && go build -o "$DBSTAGE/plugins/kling-db" ./cmd/kling-db 2>&1); then
      export KLING_PLUGIN_PATH="$DBSTAGE/plugins"; ok "kling-db plugin built with go from ext/db"
    else
      bad "go build kling-db" "the plugin built" "$(printf '%s' "$gout" | tail -3)"; DBSKIP="the kling-db plugin did not build"
    fi
  else
    DBSKIP="no kling-db plugin: install go or set KLING_DB=/path/to/kling-db"
  fi
fi
[ -n "$DBSKIP" ] || k db --help >/dev/null 2>&1 || DBSKIP="the kling-db plugin is not usable"

# 2. the golden, if none was given. Sin apk en IMG, kling db golden -from-oci
# (KLING_E2E_DB_OCI, postgres:16-alpine por defecto): la misma db-golden.sh
# sobre la imagen de Docker importada, con el constructor oci.
if [ -z "$DBSKIP" ] && [ -z "$DBG" ] && [ "$HAS_APK" = 0 ]; then
  DBOCI="${KLING_E2E_DB_OCI:-postgres:16-alpine}"; DBG="$P-pg"
  if ! curl -sSI -m 8 -o /dev/null https://registry-1.docker.io/v2/ 2>/dev/null; then
    DBSKIP="no network to fetch $DBOCI; the golden cannot be built"
  elif [ ! -s "$ROOT/lib/kling-guest" ] && ! agente_invitado; then
    DBSKIP="no guest agent for the oci builder"
  else
    info "building the golden $DBG from $DBOCI (IMG has no apk)"
    if gout=$(KLING="$KLING" k db golden -script "$HERE/db-golden.sh" -from-oci "$DBOCI" build -mem "${KLING_E2E_DB_MEM:-1G}" \
                -seed-mb "${KLING_E2E_DB_SEED_MB:-8}" -state "$DBSTAGE/golden-state" "$DBG" 2>&1 </dev/null); then
      ok "kling db golden -from-oci $DBOCI: golden $DBG"; DBBUILT=1
      DBREALDIR="$DBSTAGE/golden-state"
      [ -n "${KLING_E2E_DB_GOLDEN_PASSWORD:-}" ] || KLING_E2E_DB_GOLDEN_PASSWORD=$(cat "$DBREALDIR/$DBG/password" 2>/dev/null)
    else
      bad "kling db golden -from-oci $DBOCI" "golden built" "$(printf '%s' "$gout" | tail -4)"; DBSKIP="the golden did not build"
    fi
  fi
fi
if [ -z "$DBSKIP" ] && [ -z "$DBG" ]; then
  if ! curl -sSI -m 8 -o /dev/null https://dl-cdn.alpinelinux.org/ 2>/dev/null; then
    DBSKIP="no network to fetch postgresql16 (apk); the golden cannot be built"
  else
    GBASE="$P-pgbase"; DBG="$P-pg"; gm="$P-pgbase-m"
    info "building the golden: $GBASE (toolchain + postgresql16), then $DBG"
    if ! k run -name "$gm" -image "$IMG" -egress internet -allow-exec -mem 1G -cpus 2 >/dev/null 2>&1; then
      bad "run the base machine for the golden" "running" "failed"; DBSKIP="the golden base machine did not start"
    elif gout=$(k exec -timeout 5m "$gm" -- apk add postgresql16 postgresql16-client postgresql16-contrib tzdata 2>&1) \
         && gout=$(k save -replace -warm=false "$gm" "$GBASE" 2>&1); then
      ok "template $GBASE: toolchain + postgresql16 installed (internet egress only for this step)"
    else
      bad "template $GBASE" "apk add + save" "$(printf '%s' "$gout" | tail -3)"; DBSKIP="the golden base template was not made"
    fi
    k rm "$gm" >/dev/null 2>&1
    if [ -z "$DBSKIP" ]; then
      if gout=$(KLING="$KLING" "$HERE/db-golden.sh" build -from "$GBASE" -seed-mb "${KLING_E2E_DB_SEED_MB:-8}" -state "$DBSTAGE/golden-state" "$DBG" 2>&1); then
        ok "db-golden.sh build -from $GBASE: golden $DBG"; DBBUILT=1
        DBREALDIR="$DBSTAGE/golden-state"
        [ -n "${KLING_E2E_DB_GOLDEN_PASSWORD:-}" ] || KLING_E2E_DB_GOLDEN_PASSWORD=$(cat "$DBREALDIR/$DBG/password" 2>/dev/null)
      else
        bad "db-golden.sh build -from" "golden built" "$(printf '%s' "$gout" | tail -4)"; DBSKIP="the golden did not build"
      fi
    fi
  fi
fi

if [ -n "$DBSKIP" ]; then
  skip "$DBSKIP"
else
  DBTMP="$DBSTAGE"; export KLING_DB_STATE="$DBTMP/state"
  # El estado de la plantilla (su verificador) vive en el directorio real de kling db: sin
  # copiarlo aquí, doctor no puede comprobar que las copias rotaron la clave.
  DBREAL="$DBREALDIR/$DBG"
  if [ -d "$DBREAL" ]; then mkdir -p "$KLING_DB_STATE" && chmod 700 "$KLING_DB_STATE" && cp -a "$DBREAL" "$KLING_DB_STATE/"; fi
  DBLOG="$DBTMP/out.log"; : > "$DBLOG"
  DBU="$P-db"
  dbk() { local o rc; o=$(k db "$@" 2>&1 </dev/null); rc=$?; printf '%s\n' "$o" >> "$DBLOG"; printf '%s\n' "$o"; return $rc; }
  dbsql() { k exec -timeout 60s "$1" -- su -s /bin/sh postgres -c "psql -X -At -h /run/postgresql appdb -c \"$2\"" 2>&1; }
  dbpw() { local id; id=$(k inspect "$1" 2>/dev/null | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])'); cat "$KLING_DB_STATE/copies/$id/password" 2>/dev/null; }
  dbhost() { k db connect "$1" -dsn 2>/dev/null </dev/null | python3 -c '
import sys, urllib.parse
u = urllib.parse.urlsplit(sys.stdin.read().strip())
print(u.hostname, u.port, urllib.parse.unquote(u.username or ""), u.path.lstrip("/"))'; }
  dbhostsql() { local pw="$1" h p u d; read -r h p u d < <(dbhost "$2"); PGPASSWORD="$pw" PGSSLMODE=disable PGCONNECT_TIMEOUT=10 psql -X -At -h "$h" -p "$p" -U "$u" -d "$d" -c "$3" 2>&1; }

  out=$(dbk up "$DBG" -name "$DBU")
  contiene "$out" "ready" && ok "kling db up: ready copy" || bad "db up" "ready" "$out"
  out=$(dbsql "$DBU" "SELECT 1")
  [ "$out" = "1" ] && ok "SELECT 1 inside the copy, through the socket" || bad "SELECT 1" "1" "$out"
  PW1=$(dbpw "$DBU"); ALL="$PW1"
  [ -n "$PW1" ] && ok "the copy has its own password on the host" || bad "copy password" "a password file" "nothing"

  if ! command -v psql >/dev/null; then
    skip "no psql on this host: host-side password checks skipped"
  else
    out=$(dbhostsql "$PW1" "$DBU" "SELECT 1")
    [ "$out" = "1" ] && ok "the host gets in with the copy's password" || bad "host connection" "1" "$out"
    if [ -n "${KLING_E2E_DB_GOLDEN_PASSWORD:-}" ]; then
      [ "$PW1" != "$KLING_E2E_DB_GOLDEN_PASSWORD" ] && ok "the copy's password differs from the template's" \
        || bad "rotation" "different passwords" "equal"
      out=$(dbhostsql "$KLING_E2E_DB_GOLDEN_PASSWORD" "$DBU" "SELECT 1")
      rechazo_clave "$out" && ok "the template's password does NOT get into the copy" \
        || bad "template password" "password authentication failed" "$out"
    else
      skip "KLING_E2E_DB_GOLDEN_PASSWORD is not set: template password not tried from the host"
    fi
    dsn=$(k db connect "$DBU" -dsn 2>/dev/null </dev/null)
    # El DSN se descompone en variables PG*: la clave va por entorno, nunca en el argv de psql.
    out=$(eval "$(E2E_DSN="$dsn" python3 -c 'import os, shlex, urllib.parse as u
d = u.urlsplit(os.environ["E2E_DSN"])
for k, v in (("PGHOST", d.hostname), ("PGPORT", d.port), ("PGUSER", u.unquote(d.username or "")),
             ("PGPASSWORD", u.unquote(d.password or "")), ("PGDATABASE", d.path.lstrip("/"))):
    print("export %s=%s" % (k, shlex.quote(str(v or ""))))')"; PGCONNECT_TIMEOUT=10 psql -X -At -c "SELECT 1" 2>&1)
    [ "$out" = "1" ] && ok "connect -dsn works" || bad "connect -dsn" "1" "$(printf '%s' "$out" | tr -d '\n' | head -c 200)"
    dsn=""
  fi

  dbsql "$DBU" "CREATE TABLE e2e_mark(v text); INSERT INTO e2e_mark VALUES ('origin')" >/dev/null
  out=$(dbk fork "$DBU" -n 4)
  copies=$(printf '%s\n' "$out" | awk '/  ready  / {print $1}')
  nc=$(printf '%s\n' "$copies" | grep -c . || true)
  [ "$nc" = 4 ] && ok "fork -n 4: four ready copies" || bad "fork -n 4" "4 copies" "$out"
  distinct=1; i=0
  for c in $copies; do
    i=$((i+1)); pw=$(dbpw "$c")
    case " $ALL " in *" $pw "*) distinct=0;; esac
    [ -n "$pw" ] || distinct=0
    ALL="$ALL $pw"
    dbsql "$c" "INSERT INTO e2e_mark VALUES ('copy-$i')" >/dev/null
  done
  # Sin copias los bucles no dan ni una vuelta y el fork fallido salía aislado.
  [ "$nc" = 4 ] || distinct=0
  [ "$distinct" = 1 ] && ok "fork: four passwords, all different from each other and from the source's" || bad "fork passwords" "all distinct" "a repeat or an empty one"
  isolated=1; i=0
  for c in $copies; do
    i=$((i+1))
    rows=$(dbsql "$c" "SELECT string_agg(v, ',' ORDER BY v) FROM e2e_mark")
    [ "$rows" = "copy-$i,origin" ] || { isolated=0; info "$c sees: $rows"; }
  done
  [ "$nc" = 4 ] || isolated=0
  rows=$(dbsql "$DBU" "SELECT string_agg(v, ',') FROM e2e_mark")
  { [ "$isolated" = 1 ] && [ "$rows" = "origin" ]; } && ok "each copy sees only its own writes" || bad "fork isolation" "copy-N,origin each; source only origin" "source sees: $rows"
  for c in $copies; do dbk rm "$c" >/dev/null 2>&1; done

  out=$(dbk doctor "$DBU"); rc=$?
  { [ "$rc" = 0 ] && contiene "$out" "; 0 problem(s)"; } && ok "doctor on a clean copy: 0 problems" || bad "doctor clean" "0 problem(s)" "rc=$rc $(printf '%s' "$out" | tail -3)"
  dbsql "$DBU" "CREATE ROLE e2e_super LOGIN SUPERUSER" >/dev/null
  out=$(dbk doctor "$DBU"); rc=$?
  { [ "$rc" != 0 ] && ! contiene "$out" "; 0 problem(s)"; } && ok "doctor with a login superuser added: problems found" || bad "doctor dirty" "problems > 0" "rc=$rc $(printf '%s' "$out" | tail -3)"
  dbsql "$DBU" "DROP ROLE e2e_super" >/dev/null

  command -v psql >/dev/null && dbhostsql "$PW1" "$DBU" "SELECT 424242" >/dev/null
  out=$(dbk audit "$DBU" -since 1h)
  contiene "$out" "connect" && ok "audit shows connections" || bad "audit" "connection events" "$out"
  if contiene "$out" "424242" || contiene "$out" "SELECT" || contiene "$out" "e2e_mark"; then bad "audit has no SQL" "no SQL, no values" "$out"; else ok "audit holds no SQL"; fi

  dbsql "$DBU" "CREATE TABLE e2e_dirty(x int)" >/dev/null
  out=$(dbk reset "$DBU"); contiene "$out" "ready" || bad "db reset" "ready" "$out"
  out=$(dbsql "$DBU" "SELECT count(*) FROM pg_tables WHERE tablename IN ('e2e_dirty','e2e_mark')")
  [ "$out" = "0" ] && ok "reset gives back the template's data" || bad "reset" "0 test tables" "$out"
  PW2=$(dbpw "$DBU")
  ALL="$ALL $PW2 ${KLING_E2E_DB_GOLDEN_PASSWORD:-}"

  # Versión corta de las pruebas de 90: rol de solo lectura, rotate, snapshot/undo y rehearse.
  dbid() { k inspect "$1" 2>/dev/null | python3 -c 'import sys,json; print(json.load(sys.stdin)["id"])'; }
  dbrpw() { cat "$KLING_DB_STATE/copies/$(dbid "$1")/$2.password" 2>/dev/null; }
  dbrosql() { local h p u d; read -r h p u d < <(dbhost "$3"); PGPASSWORD="$2" PGSSLMODE=disable PGCONNECT_TIMEOUT=10 psql -X -At -h "$h" -p "$p" -U "$1" -d "$d" -c "$4" 2>&1; }
  APPROLE=$(dbhost "$DBU" | awk '{print $3}')

  dbsql "$DBU" "CREATE TABLE e2e_ro(v text); INSERT INTO e2e_ro VALUES ('a'),('b'); ALTER TABLE e2e_ro OWNER TO $APPROLE" >/dev/null
  out=$(dbk role "$DBU" -ro -name e2e_agent); rc=$?
  { [ "$rc" = 0 ] && contiene "$out" "read-only"; } && ok "role -ro: read-only role created" || bad "role -ro" "role created" "rc=$rc $out"
  ROPW=$(dbrpw "$DBU" e2e_agent)
  [ -n "$ROPW" ] && ALL="$ALL $ROPW"
  if [ -z "$ROPW" ]; then
    bad "ro role password" "a password file on the host" "nothing"
  elif ! command -v psql >/dev/null; then
    skip "no psql on this host: read-only role checks skipped"
  else
    out=$(dbrosql e2e_agent "$ROPW" "$DBU" "SELECT count(*) FROM e2e_ro")
    [ "$out" = "2" ] && ok "the ro role can SELECT" || bad "ro SELECT" "2" "$out"
    for stmt in "INSERT INTO e2e_ro VALUES ('x')" "DELETE FROM e2e_ro" "COPY (SELECT 1) TO PROGRAM 'id'" "SET ROLE postgres"; do
      out=$(dbrosql e2e_agent "$ROPW" "$DBU" "$stmt")
      contiene "$out" "ERROR" && ok "the ro role cannot: ${stmt%% *} ${stmt#* }" || bad "ro role: $stmt" "ERROR" "$out"
    done
    out=$(dbsql "$DBU" "SELECT count(*) FROM e2e_ro")
    [ "$out" = "2" ] && ok "rows intact after the ro role's attempts" || bad "data after ro" "2" "$out"
  fi
  # A fork does not inherit the ro role: the child is born without it, and its password does not get in.
  out=$(dbk fork "$DBU" -n 1); child=$(printf '%s\n' "$out" | awk '/  ready  / {print $1}' | head -1)
  if [ -z "$child" ]; then
    bad "fork with an ro role" "a ready child copy" "$out"
  else
    out=$(dbsql "$child" "SELECT count(*) FROM pg_roles WHERE shobj_description(oid, 'pg_authid') = 'kling-db:ro'")
    [ "$out" = "0" ] && ok "fork: the child does not inherit kling db role roles" || bad "ro roles in the child" "0" "$out"
    if [ -n "$ROPW" ] && command -v psql >/dev/null; then
      out=$(dbrosql e2e_agent "$ROPW" "$child" "SELECT 1")
      # Como en 90: la hija perdió también la línea de pg_hba.conf del rol, y si
      # el servidor ya la releyó rechaza antes de mirar la clave.
      { rechazo_clave "$out" || { contiene "$out" "no pg_hba.conf entry for host" && contiene "$out" 'user "e2e_agent"'; }; } \
        && ok "fork: the source's ro role password does not get into the child" \
        || bad "ro role password in the child" "password authentication failed or no pg_hba.conf entry for e2e_agent" "$out"
    fi
    ALL="$ALL $(dbpw "$child")"
    dbk rm "$child" >/dev/null 2>&1
  fi
  dbk role "$DBU" -ro -name e2e_agent -rm >/dev/null 2>&1

  if command -v psql >/dev/null; then
    ROT_OLD=$(dbpw "$DBU"); dbk rotate "$DBU" >/dev/null; ROT_NEW=$(dbpw "$DBU")
    ALL="$ALL $ROT_OLD $ROT_NEW"
    { [ -n "$ROT_NEW" ] && [ "$ROT_NEW" != "$ROT_OLD" ]; } && ok "rotate: a new password" || bad "rotate" "a different password" "same or empty"
    out=$(dbhostsql "$ROT_OLD" "$DBU" "SELECT 1")
    rechazo_clave "$out" && ok "rotate: the old password no longer gets in" \
      || bad "old password after rotate" "password authentication failed" "$out"
    out=$(dbhostsql "$ROT_NEW" "$DBU" "SELECT 1")
    [ "$out" = "1" ] && ok "rotate: the new password gets in" || bad "new password" "1" "$out"
  fi

  dbsql "$DBU" "CREATE TABLE e2e_snap(v text); INSERT INTO e2e_snap VALUES ('point')" >/dev/null
  out=$(dbk snapshot "$DBU" e2e-point); contiene "$out" "snapshot of" && ok "snapshot: restore point created" || bad "snapshot" "created" "$out"
  dbsql "$DBU" "INSERT INTO e2e_snap VALUES ('after')" >/dev/null
  out=$(dbk undo "$DBU" e2e-point); contiene "$out" "ready" || bad "undo" "ready" "$out"
  out=$(dbsql "$DBU" "SELECT string_agg(v, ',') FROM e2e_snap")
  [ "$out" = "point" ] && ok "undo: the data of the point is back" || bad "data after undo" "point" "$out"
  ALL="$ALL $(dbpw "$DBU")"
  dbk snapshot -rm "$DBU" e2e-point >/dev/null 2>&1

  dbsql "$DBU" "CREATE TABLE e2e_rh(id int); ALTER TABLE e2e_rh OWNER TO $APPROLE" >/dev/null
  RHDIR=$(mktemp -d "$DBTMP/rh.XXXXXX")
  printf 'ALTER TABLE e2e_rh ADD COLUMN extra text;\n' > "$RHDIR/001_add_col.sql"
  out=$(dbk rehearse "$DBU" -migrations "$RHDIR"); rc=$?
  { [ "$rc" = 0 ] && contiene "$out" ": OK"; } && ok "rehearse: the add-column migration passes" || bad "rehearse" "OK" "rc=$rc $(printf '%s' "$out" | tail -3)"
  rm -rf "$RHDIR"

  # kling db attach en macOS (docs/db.md): un agente en OTRA microVM entra en la
  # copia por el proxy de su kling-vz, que pide cada conexión al broker del
  # daemon. Congelar la copia corta la sesión viva y el siguiente intento falla;
  # tras el thaw vuelve; detach retira el acceso.
  AG="$P-dbag"
  dbsql "$DBU" "CREATE TABLE e2e_a(v text); INSERT INTO e2e_a VALUES ('x'),('y'); ALTER TABLE e2e_a OWNER TO $APPROLE" >/dev/null
  if ! k run -name "$AG" -image "$IMG" -mem "$MEM" -allow-exec -egress allowlist -allow example.org >/dev/null 2>&1; then
    bad "attach agent" "a machine with egress allowlist" "it did not start"
  else
    out=$(dbk attach "$AG" "$DBU"); rc=$?
    { [ "$rc" = 0 ] && contiene "$out" "attached to $DBU"; } && ok "attach on macOS: the agent gets the copy (no 501)" \
      || bad "attach" "attached to $DBU" "rc=$rc $out"
    AH="$DBU.db.internal"
    out=$(pg_probe "$AG" "$AH" PGPASSWORD "$APPROLE" appdb e2e_a)
    { contiene "$out" "PLACEHOLDER yes" && contiene "$out" "LOGIN READY" && contiene "$out" "ROWS 2"; } \
      && ok "attach: the agent gets in through its kling-vz with its placeholder (2 rows)" || bad "attach read" "PLACEHOLDER yes, LOGIN READY, ROWS 2" "$out"
    HOLD=$(mktemp "$DBTMP/hold.XXXXXX")
    pg_probe "$AG" "$AH" PGPASSWORD "$APPROLE" appdb e2e_a hold > "$HOLD" 2>&1 &
    HPID=$!
    for _ in $(seq 1 40); do grep -q HOLD "$HOLD" 2>/dev/null && break; sleep 0.5; done
    k freeze "$DBU" >/dev/null 2>&1
    wait "$HPID" 2>/dev/null
    out=$(cat "$HOLD")
    contiene "$out" "CUT" && ok "freezing the copy cuts the agent's open session" || bad "live session on freeze" "CUT" "$out"
    out=$(pg_probe "$AG" "$AH" PGPASSWORD "$APPROLE" appdb e2e_a)
    contiene "$out" "LOGIN ERROR 08006" && ok "with the copy frozen, a new attempt fails (08006)" || bad "attempt on a frozen copy" "LOGIN ERROR 08006" "$out"
    k thaw "$DBU" >/dev/null 2>&1
    out=$(pg_probe "$AG" "$AH" PGPASSWORD "$APPROLE" appdb e2e_a)
    contiene "$out" "ROWS 2" && ok "after the thaw the agent gets in again" || bad "after thaw" "ROWS 2" "$out"
    out=$(k machine audit "$AG" -tail 0 -json 2>&1)
    printf '%s\n' "$out" >> "$DBLOG"
    contiene "$out" "\"upstream\":\"machine:$(dbid "$DBU")\"" && ok "the agent's audit says machine:<id>" \
      || bad "attach audit" "machine:<id>" "$(printf '%s' "$out" | tail -2)"
    out=$(dbk detach "$AG" "$DBU"); rc=$?
    [ "$rc" = 0 ] && ok "detach" || bad "detach" "rc 0" "rc=$rc $out"
    out=$(pg_probe "$AG" "$AH" PGPASSWORD "$APPROLE" appdb e2e_a)
    { contiene "$out" "LOGIN " && ! contiene "$out" "LOGIN READY"; } && ok "after detach the agent no longer gets in" \
      || bad "after detach" "LOGIN ERROR or LOGIN DOWN" "$out"
  fi
  k rm "$AG" >/dev/null 2>&1
  dbk rm "$DBU" >/dev/null 2>&1

  # kling db branch with the post-checkout hook (the same as 7g2 in 90-e2e.sh):
  # the new branch starts with its parent's data (from the spare copy when the
  # parent did not change, from a live fork when it did), the .env inside .git
  # switches on every checkout, the other branches freeze in the background.
  if ! command -v git >/dev/null; then
    skip "no git: kling db branch not tried"
  else
    BR="$DBSTAGE/repo"; BLOG="$DBSTAGE/hook.log"; : > "$BLOG"
    export KLING
    bcopy() { (cd "$BR" && k db branch -ls -json 2>/dev/null) | python3 -c '
import sys, json
b, spare = sys.argv[1], len(sys.argv) > 2
for r in json.load(sys.stdin):
    if r["branch"] == b and bool(r.get("spare")) == spare:
        print(r["copy"]); break' "$@"; }
    # bidle: espera al settle de ESTA prueba (el kling-db de su DBSTAGE, no
    # cualquiera del sistema) y, si no acaba en 120 s, lo dice y devuelve 1.
    bidle() { local i; for i in $(seq 1 600); do pgrep -f "${DBSTAGE##*/}/plugins/kling-db branch -settle" >/dev/null || return 0; sleep 0.2; done; bad "kling db branch -settle" "finished within 120 s" "still running"; return 1; }
    bco() { local t0; t0=$(now_ms); (cd "$BR" && git checkout -q "$@" 2>>"$BLOG"); BMS=$(( $(now_ms) - t0 )); }
    benv() { grep '^PGPASSWORD=' "$BR/.git/kling-db.env" 2>/dev/null; }
    mkdir -p "$BR" && (cd "$BR" && git init -q -b main && git -c user.name=e2e -c user.email=e2e@localhost commit -q --allow-empty -m init)
    out=$(cd "$BR" && k db branch -golden "$DBG" 2>&1); printf '%s\n' "$out" >> "$BLOG"
    BMAIN=$(bcopy main)
    { [ -n "$BMAIN" ] && [ "$(stat -f %Lp "$BR/.git/kling-db.env" 2>/dev/null)" = 600 ]; } \
      && ok "db branch: a copy for main and its connection in .git (0600)" || bad "db branch main" "copy and .git/kling-db.env 0600" "$out"
    out=$(cd "$BR" && k db branch hook install 2>&1); contiene "$out" "installed" && ok "branch hook install" || bad "hook install" "installed" "$out"
    dbsql "$BMAIN" "CREATE TABLE e2e_br(v text); INSERT INTO e2e_br VALUES ('from-main')" >/dev/null
    bco -b e2e-a; ENVA=$(benv); BA=$(bcopy e2e-a)
    { [ -n "$BA" ] && [ "$(dbsql "$BA" "SELECT v FROM e2e_br")" = "from-main" ]; } \
      && ok "new branch (live fork, $BMS ms) starts with main's data" || bad "branch e2e-a" "a copy with main's row" "copy=$BA"
    bidle
    [ -n "$(bcopy main spare)" ] && ok "leaving main leaves a spare copy of it" || bad "spare of main" "a spare row in -ls" "$(cd "$BR" && k db branch -ls 2>&1)"
    bco main
    { [ "$BMS" -lt 1500 ] && [ "$(benv)" != "$ENVA" ]; } && ok "back to main: $BMS ms, and the .env switches" || bad "back to main" "< 1500 ms and another .env" "$BMS ms"
    bidle
    SPARE=$(bcopy main spare)
    bco -b e2e-b; BB=$(bcopy e2e-b)
    { [ -n "$SPARE" ] && [ "$BB" = "$SPARE" ] && [ "$(dbsql "$BB" "SELECT v FROM e2e_br")" = "from-main" ]; } \
      && ok "new branch from an unchanged main takes the spare ($BMS ms)" || bad "spare adoption" "e2e-b = $SPARE" "e2e-b=$BB"
    bidle; bco main; bidle
    dbsql "$BMAIN" "INSERT INTO e2e_br VALUES ('more-from-main')" >/dev/null
    SPARE=$(bcopy main spare)
    bco -b e2e-c; BC=$(bcopy e2e-c)
    { [ -n "$BC" ] && [ "$BC" != "$SPARE" ] && [ "$(dbsql "$BC" "SELECT count(*) FROM e2e_br")" = 2 ]; } \
      && ok "with main changed the spare is not used: e2e-c is a live fork with the new row" || bad "stale spare" "a fork with 2 rows" "e2e-c=$BC spare=$SPARE"
    bidle
    for pw in $(cat "$KLING_DB_STATE"/copies/*/password 2>/dev/null); do ALL="$ALL $pw"; done
    cat "$BLOG" >> "$DBLOG"
    (cd "$BR" && git checkout -q main 2>/dev/null); bidle
    for b in e2e-a e2e-b e2e-c main; do (cd "$BR" && k db branch -rm "$b" >/dev/null 2>&1); done
    left=$(k ps -a 2>/dev/null | grep -c "$(printf '%s' "$BMAIN" | cut -c1-9)")
    [ "$left" = 0 ] && ok "branch -rm of every branch: no copies or spares left" || bad "branch cleanup" "0 copies of the repo" "$left"
  fi

  leaks=0
  for pw in $ALL; do grep -qF -- "$pw" "$DBLOG" && leaks=$((leaks+1)); done
  [ "$leaks" = 0 ] && ok "no password in any kling db output (0 matches)" || bad "password leak" 0 "$leaks"
  unset KLING_DB_STATE
fi
rm -rf "$DBSTAGE"; unset KLING_PLUGIN_PATH
# El golden (dado o construido aquí) sirve también a la arista credential de 6h.
DBGOLD=""; [ -z "$DBSKIP" ] && DBGOLD="$DBG"

# ── 6g. grafos ───────────────────────────────────────────────────────────────
# Grafo sin aristas: todo el ciclo (up, freeze, thaw, snapshot, fork, rm). Y una
# arista link, que desde #53 (el broker de enlaces) tiene que FUNCIONAR en macOS:
# un 501 es un fallo. Lo demás de las aristas está en 6h.
step "6g. graphs (lifecycle; a link edge must work)"
if ! k graph ls >/dev/null 2>&1; then
  skip "this daemon does not know graphs (graphs capability)"
else
  G="$P-g"; GTMP=$(mktemp -d "$TMPBASE/kling-e2e-graph.XXXXXX")
  gstate() { k graph inspect "$1" -json 2>/dev/null | pyj "d['state'] + ' ' + ' '.join(n+'='+(v.get('state') or '-') for n,v in sorted(d['nodes'].items()))"; }
  cat > "$GTMP/g.yaml" <<EOF
name: $G
nodes:
  a: {image: $IMG, allow_exec: true, mem_mib: $MEM, ports: [8081]}
  b: {image: $IMG, allow_exec: true, mem_mib: $MEM, ports: [8081]}
EOF
  out=$(k graph up "$GTMP/g.yaml" 2>&1); rc=$?
  if [ $rc -ne 0 ]; then
    bad "graph up (no edges)" "graph $G up" "$out"
  else
    ok "graph up: two nodes, no edges ($(gstate "$G"))"
    out=$(k exec "$G-a" -- echo alive 2>&1); [ "$out" = alive ] && ok "graph node answers exec" || bad "graph node exec" "alive" "$out"
    k exec "$G-a" -- sh -c 'echo mark-a > /root/mark' >/dev/null 2>&1
    k graph freeze "$G" >/dev/null 2>&1; st=$(gstate "$G")
    [ "$st" = "frozen a=frozen b=frozen" ] && ok "graph freeze: both frozen" || bad "graph freeze" "frozen a=frozen b=frozen" "$st"
    k graph thaw "$G" >/dev/null 2>&1; st=$(gstate "$G")
    [ "$st" = "running a=running b=running" ] && ok "graph thaw: both running" || bad "graph thaw" "running a=running b=running" "$st"
    out=$(k exec "$G-a" -- cat /root/mark 2>&1); [ "$out" = mark-a ] && ok "the node's memory and disk survive freeze/thaw" || bad "node state after thaw" "mark-a" "$out"

    out=$(k graph snapshot "$G" -json 2>&1)
    n=$(printf '%s' "$out" | pyj "str(d['generation'])+' '+str(len(d['templates']))+' '+str(all(v.endswith('-%d' % d['generation']) for v in d['templates'].values()))")
    [ "$n" = "1 2 True" ] && ok "graph snapshot: two templates of the same generation" || bad "graph snapshot" "1 2 True" "$out"
    GSNAPS=$(printf '%s' "$out" | pyj "' '.join(d['templates'].values())")
    out=$(k graph fork "$G" -n 2 -q 2>&1); rc=$?
    GFORKS=$out
    { [ $rc -eq 0 ] && [ "$(printf '%s\n' "$GFORKS" | grep -c .)" = 2 ]; } && ok "graph fork -n 2: two new graphs" || bad "graph fork" "two names" "rc=$rc $out"
    for F in $GFORKS; do
      out=$(k exec "$F-a" -- cat /root/mark 2>&1)
      [ "$out" = mark-a ] && ok "fork $F: node a wakes with the state of the fork instant" || bad "fork $F state" "mark-a" "$out"
    done
    for F in $GFORKS; do k graph rm "$F" >/dev/null 2>&1; done

    # Una arista link: desde #53 funciona en macOS (un 501 es un fallo).
    cat > "$GTMP/e.yaml" <<EOF
name: $G-e
nodes:
  a: {image: $IMG, allow_exec: true, mem_mib: $MEM}
  b: {image: $IMG, allow_exec: true, mem_mib: $MEM, ports: [8081]}
edges:
  - {from: a, to: b, kind: link, port: 8081}
EOF
    out=$(k graph up "$GTMP/e.yaml" 2>&1); rc=$?
    if [ $rc -ne 0 ]; then
      bad "link edge on macOS" "graph up works (#53: link broker)" "$out"
    else
      gserve "$G-e-b" 8081 /srv/e
      k exec "$G-e-b" -- sh -c 'echo edge-ok > /srv/e/index.html' >/dev/null 2>&1
      glisto "$G-e-b" 8081
      out=$(ghttp "$G-e-a" http://b.graph:8081/)
      [ "$out" = "edge-ok" ] && ok "a link edge works on macOS: a -> b.graph:8081" || bad "link edge on macOS" "edge-ok" "$out"
    fi
    k graph rm -f "$G-e" >/dev/null 2>&1

    k graph rm "$G" >/dev/null 2>&1
    quedan=$(k ps -a 2>/dev/null | grep -c -- "$G" || true)
    { [ "$quedan" = 0 ] && ! k graph inspect "$G" >/dev/null 2>&1; } && ok "graph rm: no machines, no graph" || bad "graph rm" "0 machines" "machines=$quedan"
    for t in $GSNAPS; do k template rm "$t" >/dev/null 2>&1; done
  fi
  k graph rm -f "$G" >/dev/null 2>&1
  rm -rf "$GTMP"
fi

# ── 6h. grafos: aristas link y credential ────────────────────────────────────
# Lo que los tests de Go no ven en macOS: que <nodo>.graph resuelva dentro del
# invitado por el DNS de su kling-vz, que la arista llegue al otro invitado
# con el socket que entrega el broker del daemon (kling-vz nunca marca a otro
# reenvío), que un lazy despierte con la primera conexión, que ninguna arista
# llegue al agente del invitado (8080) y que un fork hable con SUS nodos. web
# -> api -> db, db lazy desde una plantilla que sirve un fichero en el 5432.
# Con KLING_E2E_DB_GOLDEN y KLING_E2E_DB_GOLDEN_PASSWORD, además una arista
# credential hacia un Postgres de verdad.
step "6h. graphs: link and credential edges"
if ! k graph ls >/dev/null 2>&1; then
  skip "the daemon does not know graphs (capability graphs)"
else
  G="$P-ge"; GDBT="$P-gdb"; GTMP=$(mktemp -d "$TMPBASE/kling-e2e-edges.XXXXXX")
  gstate() { k graph inspect "$1" -json 2>/dev/null | python3 -c 'import sys,json; g=json.load(sys.stdin); print(g["state"], " ".join(n+"="+(v.get("state") or "-") for n,v in sorted(g["nodes"].items())))'; }
  gmark() { k exec "$1" -- sh -c "echo $2 > /srv/db/mark" >/dev/null 2>&1; }
  gresolve() { k exec "$1" -- python3 -c 'import socket, sys
try:
    print(socket.gethostbyname(sys.argv[1]))
except socket.gaierror as e:
    print("NXDOMAIN", e)' "$2" 2>&1; }

  # La plantilla del nodo lazy: un servidor en el 5432 con un marcador.
  k run -name "$GDBT-m" -image "$IMG" -mem "$MEM" -allow-exec >/dev/null 2>&1 \
    && gserve "$GDBT-m" 5432 /srv/db && gmark "$GDBT-m" template && sleep 1 \
    && k commit "$GDBT-m" "$GDBT" >/dev/null 2>&1
  k rm "$GDBT-m" >/dev/null 2>&1
  cat > "$GTMP/g.yaml" <<EOF
# e2e: web -> api -> db (lazy)
name: $G
nodes:
  web: {image: $IMG, mem_mib: $MEM, allow_exec: true}
  api: {image: $IMG, mem_mib: $MEM, allow_exec: true, ports: [8081]}
  db:  {from: $GDBT, ports: [5432], wake: lazy}
edges:
  - {from: web, to: api, kind: link, port: 8081}
  - {from: api, to: db, kind: link, port: 5432}
EOF
  out=$(k graph up "$GTMP/g.yaml" 2>&1)
  if contiene "$out" "Linux-only" || contiene "$out" "501"; then
    bad "graph up with edges" "up (edges work on macOS)" "$out"
  elif ! contiene "$out" "up in"; then
    bad "graph up" "graph $G up" "$out"
  else
    ok "graph up with link edges: three nodes, db lazy without a machine ($(gstate "$G"))"
    gserve "$G-api" 8081 /srv/api
    k exec "$G-api" -- sh -c 'echo api-ok > /srv/api/index.html' >/dev/null 2>&1
    glisto "$G-api" 8081
    out=$(ghttp "$G-web" http://api.graph:8081/)
    [ "$out" = "api-ok" ] && ok "web -> api.graph:8081 through the link edge" || bad "link web -> api" "api-ok" "$out"
    st=$(gstate "$G")
    contiene "$st" "db=-" && ok "db still has no machine before its first connection" || bad "db lazy" "db=-" "$st"
    out=$(ghttp "$G-api" http://db.graph:5432/mark)
    st=$(gstate "$G")
    { [ "$out" = "template" ] && contiene "$st" "db=running"; } \
      && ok "the first connection to db.graph wakes the lazy node (db=running)" || bad "lazy wake" "template, db=running" "$out / $st"
    out=$(gresolve "$G-web" db.graph)
    contiene "$out" "NXDOMAIN" && ok "web does not resolve db.graph (no edge)" || bad "db.graph from web" "NXDOMAIN" "$out"
    out=$(gresolve "$G-web" example.org)
    contiene "$out" "NXDOMAIN" && ok "egress none: nothing outside *.graph resolves" || bad "example.org from web" "NXDOMAIN" "$out"
    # El agente del invitado (8080) no es una arista: ni desde el nombre del
    # grafo ni probando la pasarela a mano.
    out=$(ghttp "$G-web" http://api.graph:8080/)
    contiene "$out" "FAILED" && ok "api.graph:8080 (the guest agent) is not reachable" || bad "api.graph:8080" "FAILED" "$out"
    out=$(ghttp "$G-web" http://172.16.0.1:5432/mark)
    contiene "$out" "FAILED" && ok "web can't reach db through the gateway by port (no edge)" || bad "gateway:5432 from web" "FAILED" "$out"
    out=$(k machine audit "$G-web" -json 2>&1)
    contiene "$out" '"kind":"link"' && ok "web's audit has the connection (kind link)" || bad "audit link" '"kind":"link"' "$(printf '%s' "$out" | tail -2)"

    # Un nodo congelado despierta con la siguiente conexión; el grafo entero
    # se congela y descongela con sus aristas.
    k freeze "$G-api" >/dev/null 2>&1
    out=$(ghttp "$G-web" http://api.graph:8081/)
    st=$(gstate "$G")
    { [ "$out" = "api-ok" ] && contiene "$st" "api=running"; } \
      && ok "a frozen node wakes up with the next connection" || bad "wake frozen api" "api-ok, api=running" "$out / $st"
    k graph freeze "$G" >/dev/null 2>&1
    st=$(gstate "$G")
    [ "$st" = "frozen api=frozen db=frozen web=frozen" ] && ok "graph freeze: all three frozen" || bad "graph freeze" "frozen api=frozen db=frozen web=frozen" "$st"
    k graph thaw "$G" >/dev/null 2>&1
    out=$(ghttp "$G-web" http://api.graph:8081/)
    [ "$out" = "api-ok" ] && ok "after graph thaw the edge still works" || bad "link after thaw" "api-ok" "$out"

    gmark "$G-db" before-the-fork
    out=$(k graph fork "$G" -n 1 -q 2>&1); rc=$?
    GF=$(printf '%s\n' "$out" | head -1)
    if [ "$rc" != 0 ] || [ -z "$GF" ]; then
      bad "graph fork" "one new graph" "rc=$rc $out"
    else
      gmark "$G-db" original-after
      out=$(ghttp "$GF-api" http://db.graph:5432/mark)
      [ "$out" = "before-the-fork" ] && ok "fork: its api reaches ITS db (state of the fork instant)" \
        || bad "fork api -> db" "before-the-fork (not original-after)" "$out"
      out=$(ghttp "$G-api" http://db.graph:5432/mark)
      [ "$out" = "original-after" ] && ok "the original keeps its db (the fork does not reach it)" || bad "original after fork" "original-after" "$out"
      k graph rm "$GF" >/dev/null 2>&1
    fi

    # Arista credential hacia un Postgres de verdad (la plantilla de kling db).
    GCG="${KLING_E2E_DB_GOLDEN:-$DBGOLD}"
    if [ -n "$GCG" ] && [ -n "${KLING_E2E_DB_GOLDEN_PASSWORD:-}" ]; then
      GC="$P-gc"
      cat > "$GTMP/gc.yaml" <<EOF
name: $GC
nodes:
  app: {image: $IMG, mem_mib: $MEM, allow_exec: true}
  pg:  {from: $GCG, ports: [5432]}
edges:
  - {from: app, to: pg, kind: credential, port: 5432, user: ${KLING_E2E_DB_GOLDEN_USER:-app}, database: ${KLING_E2E_DB_GOLDEN_DB:-appdb}, env: PGPASSWORD, secret_env: E2E_GC_PASS}
EOF
      out=$(E2E_GC_PASS="$KLING_E2E_DB_GOLDEN_PASSWORD" k graph up "$GTMP/gc.yaml" 2>&1)
      if ! contiene "$out" "up in"; then
        bad "graph up with a credential edge" "up" "$out"
      else
        out=$(pg_probe "$GC-app" pg.graph PGPASSWORD "${KLING_E2E_DB_GOLDEN_USER:-app}" "${KLING_E2E_DB_GOLDEN_DB:-appdb}")
        { contiene "$out" "PLACEHOLDER yes" && contiene "$out" "LOGIN READY"; } \
          && ok "credential edge: app gets into pg.graph with only a placeholder (egress none)" || bad "credential edge" "PLACEHOLDER yes, LOGIN READY" "$out"
        out=$(k machine audit "$GC-app" -json 2>&1)
        case "$out" in *"$KLING_E2E_DB_GOLDEN_PASSWORD"*) bad "password in the audit" "absent" "present";; *) ok "the audit of the credential edge holds no password";; esac
      fi
      k graph rm "$GC" >/dev/null 2>&1
    else
      skip "credential edge: no Postgres golden (6f skipped and KLING_E2E_DB_GOLDEN/_PASSWORD are not set)"
    fi

    k graph rm "$G" >/dev/null 2>&1
    left=$(k ps -a 2>/dev/null | grep -c -- "$G" || true)
    { [ "$left" = 0 ] && ! k graph inspect "$G" >/dev/null 2>&1; } \
      && ok "graph rm: no machines, no graph" || bad "graph rm" "0 machines" "machines=$left"
  fi
  k graph rm -f "$G" >/dev/null 2>&1
  k template rm "$GDBT" >/dev/null 2>&1
  rm -rf "$GTMP"
fi

# El golden de 6f, si lo construyó este script, ya no hace falta.
if [ "$DBBUILT" = 1 ]; then k template rm "$DBG" >/dev/null 2>&1; [ -n "${GBASE:-}" ] && k template rm "$GBASE" >/dev/null 2>&1; fi

# ── 9. nada suelto ───────────────────────────────────────────────────────────
step "9. leftovers"
k template rm "$SNAP" >/dev/null 2>&1
stop_daemon
sleep 1
n=$(our_vmms); [ "$n" = 0 ] && ok "no $VMMB of this test left" || bad "$VMMB leftovers" 0 "$n"
n=$(apple_vms); [ "$n" -le "$APPLE_BEFORE" ] && ok "no Apple VM process left ($n, $APPLE_BEFORE before the test)" || bad "Apple VM leftovers" "$APPLE_BEFORE" "$n"
n=$(our_links); [ "$n" = 0 ] && ok "no /tmp/kling-$(id -u) link into the test root left" || bad "short links" 0 "$n"

step "numbers"
info "cold boot to agent:     ${COLD_MS} ms"
info "freeze / thaw:          ${FREEZE_MS:-?} / ${THAW_MS:-?}"
info "run -from (3 at once):  p50 ${RUNFROM_P50} ms"
info "exec round trip:        p50 ${EXEC_P50} ms"
info "footprint running:      ${FP_RUN} MiB (mem ${MEM})"
info "footprint thawed:       ${FP_THAW} MiB, replica ${FP_RESTORED} MiB, squeezed ${FP_SQUEEZED} MiB"
info "burst of $BURST:           p50 ${BURST_P50} ms, p95 ${BURST_P95} ms, peak ${peak} MiB"
info "live share (rw):        write ${SH_W:-?}, read ${SH_R:-?}; ${SH_SMALL:-?}"

printf "\n\033[1m%d ok · %d failed · %d skipped\033[0m\n" "$pass" "$fail" "$skipped"
[ "$fail" -eq 0 ] || exit 1
if [ "$skipped" -gt 0 ] && [ "${KLING_E2E_STRICT:-0}" = 1 ]; then
  echo "KLING_E2E_STRICT=1: $skipped part(s) skipped, so this run does not count as a full e2e" >&2
  exit 1
fi
