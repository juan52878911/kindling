# kindling: la guía completa

> Esta es la versión larga del README del proyecto, guardada entera cuando el
> [README](../README.es.md) se recortó a una introducción rápida: por qué microVMs, la
> arquitectura, cada área del CLI (snapshots dorados, red, volúmenes, sandboxes,
> extensiones, `kling db`, grafos, discos copy-on-write), rendimiento y densidad,
> seguridad y operación, con las cifras medidas. El resto de [`docs/`](README.md)
> profundiza en cada tema; la documentación publicada está en
> [kindling.asccilabs.com](https://kindling.asccilabs.com). En inglés:
> [`guide.md`](guide.md).

Un runtime de microVMs Firecracker con snapshots dorados: máquinas que despiertan en
milisegundos desde un fichero en disco, con aislamiento a nivel de kernel, detrás de un CLI
al estilo de docker llamado `kling`. Lo que corre dentro lo decides tú, y `kling` crece con
extensiones.

> Estado: **1.0 — estable: el núcleo, el API del daemon y la CLI siguen SemVer ([`compatibilidad.md`](compatibilidad.md)), en Linux y en macOS.** `kling` gestiona
> microVMs con red, snapshots dorados, aislamiento, volúmenes persistentes, imágenes por
> capas, eventos, constructores de imágenes, un API del daemon documentado y sandboxes de
> usar y tirar con exec en streaming. Alojar servidores MCP bajo demanda — el uso para el
> que nació kindling — y los sandboxes multiinquilino son **extensiones** que viven en
> este mismo repositorio ([`ext/mcp`](../ext/mcp), [`ext/sandbox`](../ext/sandbox)) y salen en
> la misma release: `kling plugin install mcp`. Todos los binarios de una release son
> compatibles entre sí. En el [CHANGELOG](../CHANGELOG.md) está lo que trajo cada versión.

**El invitado se asume hostil**: no se sabe qué código acabará corriendo dentro. En
[SECURITY.md](../SECURITY.md) están el modelo de amenaza, las barreras que hay y — sobre
todo — lo que NO está resuelto todavía.

## De un vistazo

Los números de abajo están medidos, no estimados — el cómo y el dónde, en las secciones
enlazadas. Los tiempos (arranque, restauración, descongelado, concurrencia) no se repiten
aquí: los que siguen vigentes, con su hardware y su método, están en
[`benchmarks.md`](benchmarks.md) (inglés).

| | Medido |
|---|---|
| RAM de una máquina `frozen` | **0** — es un fichero en disco, no un proceso |
| Densidad | **142 microVMs en 3,9 GB** de RAM del host |
| 10 instancias de un mismo dorado | **+68 MiB** en total (12× más denso que arrancar en frío) |
| Disco por servicio, con imágenes por capas | **1300 MiB → 433 MiB** en un parque de 7 servicios |

## Índice

<details open>
<summary><b>Desplegar / plegar</b></summary>

**La idea**
· [Por qué microVMs y no contenedores](#por-qué-microvms-y-no-contenedores)
· [Arquitectura](#arquitectura)
· [Números medidos](#números-medidos)

**Primeros pasos**
· [Instalación](#instalación)
· [Primeros comandos](#primeros-comandos)
· [Dejar el runtime listo](#dejar-el-runtime-listo--kling-up)
· [Conectar con el daemon](#conexión)
· [Configuración](#configuración)
· [En un Mac (Apple Silicon)](#en-un-mac-apple-silicon)

**El CLI**
· [kling](#kling)
· [Snapshots dorados](#snapshots-dorados)
· [Ciclo de vida y robustez](#ciclo-de-vida-y-robustez)
· [Red](#red-un-namespace-por-microvm)

**Sandboxes**
· [Sandboxes para agentes de código](#sandboxes-para-agentes-de-código)

**Extensiones**
· [Extensiones: servidores MCP y más](#extensiones)
· [kling-mcp](#kling-mcp-servidores-mcp-bajo-demanda)
· [kling-sandbox](#kling-sandbox-sandboxes-multiinquilino)
· [Escribir una extensión](#escribir-una-extensión)

**Almacenamiento**
· [Volúmenes](#volúmenes-lo-que-sobrevive-a-la-microvm)
· [Una biblioteca de paquetes compartida](#una-biblioteca-de-paquetes-compartida)
· [Compartir una carpeta del host](#compartir-una-carpeta-del-host)
· [LLM pequeños bajo demanda (VON)](#llm-pequeños-bajo-demanda-von)
· [Chispa: un clasificador diminuto para decisiones pequeñas](#chispa-un-clasificador-diminuto-para-decisiones-pequeñas)
· [Gateway de IA](#gateway-de-ia-muchos-modelos-listos-ninguno-encendido-247)
· [Demo: una habitación](#demo-una-habitación-con-modelos-serverless)
· [Una Postgres por microVM: kling db](#una-postgres-por-microvm-kling-db)
· [Grafos: kling graph](#grafos-un-entorno-entero-en-un-fichero)
· [Discos copia al escribir](#discos-copia-al-escribir)
· [Qué persiste y qué no](#qué-persiste-y-qué-no)

**Rendimiento y densidad**
· [Coste en disco](#coste-en-disco)
· [Imágenes por capas](#imágenes-por-capas-una-base-por-familia-de-runtime)
· [Densidad](#densidad-por-qué-el-snapshot-dorado-lo-cambia-todo)
· [Devolver la RAM: squeeze, top, /metrics](#devolver-la-ram-squeeze-top-y-metrics)
· [Despertares más rápidos](#despertares-más-rápidos-hijo-caliente--bundle--techo-de-cpu)

**Seguridad**
· [Aislamiento](#aislamiento)
· [Egress: none, internet, allowlist](#egress-none-internet-o-una-allowlist-de-dominios)
· [Secretos vía MMDS](#secretos-que-nunca-tocan-un-snapshot-mmds)
· [Proxy de credenciales](#claves-que-el-invitado-nunca-ve-el-proxy-de-credenciales)

**Operación**
· [Informe de topología](#informe-de-topología)
· [Memoria: real vs caché](#memoria-qué-es-real-y-qué-es-caché)

**Referencia**
· [Convenciones del CLI: salida, JSON, flags](#convenciones-del-cli-salida-json-flags)
· [Códigos de salida](#códigos-de-salida)
· [Requisitos](#requisitos)
· [Scripts](#scripts)
· [Mapa de la documentación](#mapa-de-la-documentación)
· [Hoja de ruta](#hoja-de-ruta)

</details>

## Por qué microVMs y no contenedores

Un servidor MCP es un proceso de Node o Python de 50-100 MB. Meterlo en una microVM no
ahorra recursos frente a un contenedor — cuesta más, porque cada microVM arranca su
propio kernel.

La razón de hacerlo es otra: **una IA local ejecutando herramientas arbitrarias de código
abierto es código no confiable**. El aislamiento de un contenedor es un namespace del
kernel compartido; el de una microVM es una frontera de hipervisor. Esa es la única
justificación honesta del proyecto, y conviene tenerla clara antes de escribir una línea
más.

## Arquitectura

```mermaid
flowchart TD
    A["Tu agente<br/>(Claude Code, opencode, un modelo local…)"] -- "MCP / Streamable HTTP" --> G[gateway]
    G -- link --> E["servidor externo<br/>(fuera de kindling)"]
    G -- "restaura y proxya a :8080/mcp" --> V1["µVM servicio<br/>puente → stdio"]
    G --> V2["µVM servicio<br/>HTTP nativo"]
    G --> V3["µVM efímera<br/>muere al terminar"]
    D[daemon] -. "ciclo de vida · red · snapshots<br/>un namespace de red cada una" .- V1
    D -.- V2
    D -.- V3
```

El **gateway** recibe la llamada, restaura el snapshot que corresponde, proxya la
petición y siega la microVM cuando expira su TTL. Dentro del invitado llama siempre al
mismo sitio, `:8080/mcp`, hable el servidor stdio (con `kling-bridge` traduciendo) o
Streamable HTTP nativo (sin nada en medio).

El **daemon** gestiona el ciclo de vida y es el único que alcanza a los invitados: sus IP
solo existen en la red del host. Por eso expone `POST /machines/{ref}/guest`, que reenvía
una petición HTTP al servidor de dentro. Sin él, `kling mcp import` solo funcionaría
ejecutando el CLI en el propio host — por SSH la sonda no tiene ruta y agota el tiempo.

## Números medidos

Los tiempos de arranque, snapshot y restauración dependen del host y se han vuelto a medir
desde las primeras cifras de esta guía, así que no se citan aquí. Los vigentes, con su
hardware y el script que reproduce cada uno, están en [`docs/benchmarks.md`](benchmarks.md)
(inglés).

**La conclusión que define la arquitectura:** un arranque en frío de segundos hace inviable el modelo de
una-microVM-por-petición. Los 125 ms que anuncia Firecracker asumen un kernel recortado y
un rootfs mínimo en metal desnudo. Con snapshot/restore, despertar es imperceptible dentro
de una llamada a herramienta.

Por tanto: **cada herramienta arranca una vez, se congela con el servidor MCP ya
escuchando, y el gateway la restaura bajo demanda.** El snapshot no es una optimización
opcional; es lo que sostiene todo lo demás.

---

# Primeros pasos

## Instalación

**Opción rápida — binarios precompilados (recomendada):**

```sh
# macOS / Linux — una línea, sin dependencias
curl -fsSL https://raw.githubusercontent.com/juan52878911/kindling/main/scripts/install.sh | sh

# Con extensiones de la misma release (servidores MCP, sandboxes):
curl -fsSL .../install.sh | sh -s -- --with mcp,sandbox

# Versión concreta (por defecto instala la última release; encima de una
# instalación que ya existe pide --force, o usa kling upgrade -tag):
curl -fsSL .../install.sh | sh -s -- --tag v1.0.0

# Prefijo personalizado:
curl -fsSL .../install.sh | sh -s -- --prefix ~/.local
```

Los binarios se publican en
[Releases](https://github.com/juan52878911/kindling/releases) para **linux/amd64**,
**linux/arm64**, **darwin/amd64** y **darwin/arm64**. Cada release lleva un
`SHA256SUMS`, y el script de instalación verifica el checksum antes de mover nada al
disco. **Windows no está soportado** — el código usa syscalls POSIX (`syscall.Kill`,
`Setsid`, `Stat_t`).

**Actualizar — `kling upgrade`:**

```sh
sudo kling upgrade               # Linux: el daemon de kling.service, a la última release
kling upgrade -tag v1.0.0        # macOS (agente de launchd), o una release concreta
kling upgrade -dry-run           # baja, verifica e imprime el plan
kling upgrade -rollback          # vuelve a los binarios guardados por la última,
                                 # también con el daemon caído (lee su unidad)
```

Verifica cada binario contra el `SHA256SUMS` de la release, comprueba que el kling nuevo
lee el estado del disco, guarda una copia de los binarios de ahora, reinicia el daemon
(las microVMs que corren siguen corriendo), comprueba `/info`, las máquinas y los
dorados, y vuelve atrás solo si algo falla. Antes de volver atrás congela otra vez, con el
daemon nuevo, las máquinas que estaban congeladas y que el nuevo despertó, para que el
viejo nunca despierte una memoria más vieja que su disco. Solo corre una actualización a la
vez sobre una raíz. Se ejecuta en el host del daemon: con un contexto `ssh://` imprime la
orden para pegar allí, con sus banderas. Encima de una instalación que ya existe,
`install.sh` remite aquí y solo reinstala con `--force`. Detalles:
[docs/actualizar.md](actualizar.md).

**Desde fuentes — `make`:**

```sh
make install                              # el CLI en tu máquina
make deploy HOST=ssh://juan@192.168.2.60  # el daemon en el host con KVM
```

`make install` elige el primer directorio escribible de tu PATH y **no pide sudo**:
instalar una herramienta de usuario no debería requerirlo. Fuérzalo con
`make install PREFIX=/usr/local` si la prefieres de sistema.

`make deploy` compila para `linux/amd64`, copia el binario y la unidad de systemd, y
arranca el servicio. La unidad entrega el socket al usuario con el que entras por SSH,
para no tener que correr el cliente entero bajo sudo. La compilación es paramétrica por
arquitectura con `GOARCH`: para desplegar a un host arm64, `make deploy GOARCH=arm64
HOST=ssh://...` (el binario sale como `kling-linux-arm64`).

Detalles del ciclo de releases: [`docs/releases.md`](releases.md).

## Primeros comandos

```sh
kling doctor                      # daemon, versión del CLI y del daemon, extensiones, completado: cada ✗ con su arreglo
kling try -- uname -a             # sandbox de usar y tirar: crea, ejecuta, devuelve su código y lo borra
kling try -image toolchain        # sin comando: una shell interactiva, borrada al salir (-keep la conserva)
kling ai up                       # gateway de IA con ./ai.json o ~/.config/kling/ai.json en 127.0.0.1:8080
```

`kling doctor` sale con 1 solo si algo falla (los avisos, como el completado sin cargar,
no cuentan), así que sirve también en scripts. `kling ai up` imprime la URL y un `curl` para probarlo antes de
empezar a servir. Cuando un comando falla, el error trae una segunda línea, `try: …`,
con el siguiente comando que ejecutar (`kling doctor`, `kling ps -a`,
`kling image ls`…).

Otros de uso diario:

```sh
kling help run                    # solo la ayuda de un comando
kling logs -f <máquina>           # sigue la consola hasta que deja de correr
kling template ls | inspect <nombre> | rm <nombre>
kling template pool <nombre> -n 2 # mantiene 2 copias despiertas: run -from reclama una en vez de restaurar (apagado por defecto; -n 0 lo apaga)
kling version                     # versión del CLI y del daemon (-json)
kling completion install          # escribe el script de completado y dice qué línea añadir al rc
```

## Dejar el runtime listo — `kling up`

```sh
kling up        # comprueba KVM, nftables, el usuario kindling, artefactos e imágenes
kling status    # diagnóstico de una pasada: daemon, gateway y los agentes que encuentre
```

`kling up` **imprime** los comandos que necesitan privilegios en vez de ejecutarlos:
dejar que un instalador toque nftables y cree usuarios de sistema por su cuenta es pedir
una confianza que no hace falta pedir. El kernel y la imagen base van dentro del binario,
así que no hay ningún script que correr antes.

Los dos fallos que caza — los que cuestan una tarde si se cuelan — son un `nft` ausente
(las microVMs arrancan sin red) y un usuario `kindling` ausente. Lo segundo ya no es
silencioso: con el `jailer` instalado y sin ese usuario, el daemon **se niega a arrancar
máquinas** (`refusing to start: jailer would run Firecracker as ROOT ...`) en vez de
jailear Firecracker como root, como hacía antes con un aviso (por qué, en
[SECURITY.md §11](../SECURITY.md#11-jailer-obligatorio-por-defecto-en-linux)). Para
migrar un host que venía arrancando así:

```sh
sudo useradd --system --no-create-home --shell /usr/sbin/nologin kindling
sudo usermod -aG kvm kindling
sudo systemctl restart kling     # la decisión se toma al arrancar el daemon
```

Si el usuario del VMM tiene otro nombre, pásalo con `-run-as` (o `KLING_RUN_AS`); tiene
que estar en el grupo `kvm`. `KLING_JAILER=1` sigue arrancando con el modo viejo (jailer
como root) para quien lo acepte, con un «SECURITY WARNING» en el log de arranque; y
`KLING_JAILER=0` arranca sin jailer. Ninguno de los dos es una migración: son salidas
explícitas que dejan el VMM con más poder del necesario.

## Conexión

El mismo binario es CLI y daemon. `kling daemon` corre donde esté KVM; el CLI le habla
por un socket Unix, en local o a través de SSH:

```sh
export KLING_HOST=ssh://juan@192.168.2.60   # daemon remoto
export KLING_HOST=/run/kling.sock           # daemon local
```

**El daemon nunca escucha en un puerto de red.** Controlar microVMs equivale a root en su
host: puede montar discos y arrancar kernels arbitrarios. Exponerlo por TCP repetiría el
error que le ha costado a Docker una década de servidores comprometidos. Para el acceso
remoto usa SSH con la misma técnica que `docker context`: en vez de exigir socat o nc al
otro lado, invoca `kling dial-stdio`, que puentea la tubería SSH con el socket local.

## Configuración

Contextos con nombre, al estilo de `docker context`, para no cargar con `KLING_HOST`:

```sh
kling context add lab ssh://juan@192.168.2.60 -description "Proxmox de casa"
kling context use lab
kling context ls
```

Y valores por defecto, para no repetir las mismas opciones en cada `run`:

```sh
kling config set defaults.image min
kling config set defaults.ttl_seconds 600
kling config set gateway.idle 5m
kling config set daemon.vmm hv        # el VMM del daemon local: firecracker (Linux); auto, hv o vz (macOS)
kling config show
```

`daemon.vmm` lo lee el daemon que corre con ese usuario; vacío es el de la plataforma
(`auto` en macOS, que elige `hv` si `kling-hv` pasa su sonda y si no `vz`;
`firecracker` en Linux; ver [`mac.md`](mac.md)), y se valida contra la máquina en la que corre.
`KLING_VMM` lo sustituye con un nombre de backend o la ruta de un binario.

El fichero vive en `~/.config/kling/config.json` — también en macOS: `UserConfigDir()`
lo pondría bajo `~/Library/Application Support`, que está bien para apps de escritorio
pero sorprende en un CLI.

**Precedencia:** `-H` > `$KLING_HOST` > contexto activo > `$KLING_SOCKET` > socket local. El flag siempre
gana, así que una invocación puntual no te obliga a cambiar de contexto.

El autocompletado viene con el binario: `source <(kling completion bash)` o
`source <(kling completion zsh)`.

## En un Mac (Apple Silicon)

**Nativo (v0.9, macOS 14+):** el daemon corre en el propio Mac con el backend `vz` —un
ayudante `kling-vz` por microVM que habla el API de Firecracker sobre
Virtualization.framework—. Sin root y sin VM Linux. Los constructores sin root (`debian`,
`oci`, `android` y `kling image import`) corren en el Mac; las imágenes de los
constructores de shell (`min`, MCP...) se construyen en un host Linux arm64 y se traen
con `kling image copy <nombre> -from ssh://usuario@host`. Cada restauración cuesta
~350 MiB (no se comparte la memoria del dorado), y no hay techo de CPU ni jailer. Instalación, agente de launchd y
límites: [`docs/mac.md`](mac.md).

```sh
make install && make vz && brew install e2fsprogs
kling up -check
kling image copy min -from ssh://usuario@host-linux-arm64
```

**Dentro de una VM Linux:** Firecracker no corre nativo en macOS. En un **M3 o superior** con macOS 15+ corre dentro
de una VM Linux aarch64 con virtualización anidada — **soportado, con límites**: los
arranques en frío son más lentos bajo KVM anidado (~16 s por réplica nueva frente a ~3 s
en Linux nativo, con palancas medidas para bajarlo a ~2,5 s), así que vale para
desarrollo local y evaluación, no para alta concurrencia.

```sh
make deploy-mac HOST=ssh://...   # atajo: despliegue GOARCH=arm64 a la VM de Lima
```

La receta reproducible completa — configuración de Lima, requisitos de nested virt, y
las tres palancas medidas para acelerar el arranque en frío (`-bundle`, `-cpu-pct 100`,
modo http-proxy) — está en [`docs/mac-arm64.md`](mac-arm64.md).

---

# El CLI

## kling

> Las transcripciones de abajo están reproducidas tal cual: lo que ves aquí es lo que la
> herramienta imprime de verdad (el CLI habla inglés).

```
$ kling status -v
endpoint:     ssh://juan@192.168.2.60
daemon:       0.1.0
root:         /var/lib/kindling
KVM:          yes
firecracker:  Firecracker v1.16.1
machines:     7

$ kling run -name mcp-demo
efad9e5f7003  mcp-demo  booted cold in 54 ms
# (la siguiente run de la misma imagen restaura su snapshot por imagen:
#  "started from its image snapshot", ver docs/snapshot-imagen.md)

$ kling freeze mcp-demo
efad9e5f7003  frozen  (754 ms, 256 MiB on disk)

$ kling ps
ID             NAME       IMAGE     STATE   CPU/MEM    DISK   EGRESS   AGE   LAST OP
efad9e5f7003   mcp-demo   default   frozen  1/256MiB   81M    none     17s   freeze 754ms, 256MiB

$ kling thaw mcp-demo
efad9e5f7003  running  (22 ms)
```

El estado **`frozen`** es lo que separa a kindling de un runtime de contenedores: la
máquina está congelada en disco, no quema ni CPU ni RAM, y despierta en decenas de
milisegundos.

## Snapshots dorados

Congela una máquina una vez e instancia N copias que **comparten su memoria**:

```
$ kling save plantilla golden
golden  golden snapshot  (80M of memory)
instantiate with:  kling run -from golden

$ kling run -from golden -name g1
a3f9...  g1  instantiated from golden in 34 ms

$ kling template
NAME     IMAGE     CPU/MEM    MEMORY   DISK   INSTANCES   AGE
golden   default   1/256MiB   80M      80M    10          21s

$ kling events
23:52:20  machine.frozen   mcp-demo  frozen in 754 ms (256 MiB on disk)
23:52:20  machine.thawed   mcp-demo  thawed in 22 ms
```

`kling save` **exige que el invitado esté sirviendo** antes de congelar un dorado
(`-wait`, 2 min por defecto, como la API). Un snapshot tomado antes de tiempo restaura en 26 ms y luego
no contesta — minutos u horas después, con un error que no menciona el commit. Si el
invitado no sirve, commit se niega y explica la cadena entera; `-force` salta la
comprobación y `-replace` sustituye un snapshot existente de forma atómica.

Por defecto el snapshot se congela con un **hijo caliente sin ligar** dentro, así que el
dorado no paga el arranque del runtime al restaurar (arrancar `node` son 300-500 ms de
cualquier despertar). Eso triplica aproximadamente el coste en disco del snapshot — 39 MB
→ 120 MB en un servicio node — así que `kling save -warm=false` cambia latencia de
despertar por disco cuando alojas muchos servicios.

## Ciclo de vida y robustez

```sh
$ kling run -image min -ttl 300 -cpu-pct 25 -egress internet
$ kling logs <ref> -tail 50        # consola serie: la única ventana hacia dentro
```

- **`-ttl`** congela la máquina por sí sola pasado ese tiempo. Congela, no mata: deja de
  costar CPU y RAM, pero vuelve en milisegundos. Es lo que hace serverless el modelo.
- **`-cpu-pct`** acota el uso de CPU con su propio cgroup (50% de un core por defecto).
- **Reconciliación al arrancar**: el daemon compara su estado guardado con la realidad
  del host, readopta las microVMs que siguen vivas y limpia namespaces y cgroups
  huérfanos. Antes de readoptar una le pregunta a su VMM en qué estado está: si el
  reinicio cortó un `freeze` o un `pause` y el invitado quedó en pausa figurando
  `running`, la reanuda (o, si su volcado ya estaba sellado, la deja `warm`); si cortó un
  `commit` con el disco de la plantilla apuntando al del snapshot, mata su VMM y la deja
  `failed` (su disco propio queda como estaba en la pausa; `kling start` la arranca).
- **`kling rm` con el VMM vivo**: si el VMM sobrevive al SIGKILL, la máquina borrada
  (`~rm-<id>`) conserva sus volúmenes hasta que muere, y otro `run` que los pida en
  escritura se niega («volume is mounted by ~rm-…») en vez de montar un ext4 que ese VMM
  sigue escribiendo.
- **`state.json` y `fondos.json` son 0600**: guardan el inventario (IPs, reenvíos,
  dueños). Solo los lee el daemon.
- **Guardián continuo**: cada 10 s comprueba que lo que dice estar `running` corre de
  verdad. Una máquina cuyo proceso desapareció pasa a `failed` y libera sus recursos.
- **Los bucles de fondo contienen sus pánicos.** Cada iteración del reconciliador, el
  segador y el persistidor de estado va envuelta en un `recover()`: un nil-pointer en un
  bucle de fondo mataba el daemon y dejaba huérfanas todas las microVMs.

**Reiniciar el daemon no mata las microVMs.** La unidad lleva `KillMode=process`; sin
eso systemd arrastra el cgroup entero y se lleva por delante las máquinas en marcha.

La otra cara: solo las recoge un daemon que vuelva **con la misma raíz**. Un daemon
privado o de pruebas que se para para no volver (y cuya raíz se borra) deja sus VMM
vivos con su RAM, su red y sus ficheros abiertos, y no caducan, porque el TTL lo aplica
el daemon. Antes de pararlo, `kling stop` o `kling rm` de sus máquinas; si no se hizo,
el registro del cierre dice cuántas siguen. La máquina de preparación de un snapshot
por imagen (`kling-imgprep-*`) no se queda: el cierre la cancela y espera a que se
borre.

### Medido con 8 instancias

```
RAM añadida:          113 MiB   (14 MiB por instancia)
conectividad:         9/9
VMM sin privilegios:  9/9
cgroups activos:      9
```

## Red: un namespace por microVM

```
$ kling topo
kindling  ssh://juan@192.168.2.60
          KVM ok · Firecracker v1.16.1

  host  172.30.0.0/16
   ├─◆ golden           golden snapshot · 82M shared memory
   │  ├── g3             running  172.30.0.18     ⌀   384K  thaw 28ms
   │  ├── g2             running  172.30.0.14     ⌀   384K  thaw 26ms
   │  └── g1             running  172.30.0.10     ⌀   384K  thaw 41ms
   │
   └─◆ (booted cold)
      └── plantilla      running  172.30.0.6      ⌀     8M  boot 46ms

  4 running · 0 frozen · 0 stopped   disk: 9M own + 83M shared
  egress:  ⌀ isolated   → internet (private networks are always blocked)
```

**El problema:** un snapshot graba el nombre del dispositivo TAP del host. Si N
instancias restauran del mismo dorado, las N piden el mismo TAP y chocan. Y no se puede
reasignar sin más: Firecracker no permite parchear `host_dev_name`.

**La solución:** un namespace de red por microVM. Dentro de cada uno el TAP se llama
siempre `tap0` y el invitado tiene siempre la misma IP, así que **un snapshot vale para
todas**. Toda la diferenciación ocurre en el host, al otro lado de un veth:

```
        host                  │  netns kl-<id>          │  microVM
 vh-<id> 172.30.a.b/30 ◄─veth─► vg-<id> 172.30.a.b+1    │
                              │ tap0    172.16.0.1/30   ├─ eth0 172.16.0.2
```

El invitado se configura solo desde el parámetro `ip=` del kernel, sin necesitar
herramientas de red dentro de la imagen. Desde el host cada máquina es alcanzable en la
IP de su namespace, que hace DNAT hacia el invitado.

Es el mismo enfoque que usa AWS Lambda, y por la misma razón.

---

# Sandboxes para agentes de código

Un agente escribe un script y necesita ejecutarlo sin tocar tu máquina. `kling` le da
una microVM de usar y tirar: despierta de un snapshot en milisegundos, no tiene red salvo
que se pida, transmite la salida de lo que se le mande ejecutar y se destruye sola al
vencer su tiempo de vida.

```sh
kling image toolchain                          # una imagen con node, npm, python3 y pip
kling sandbox create -image toolchain -name sb  # ~5 s en frío
kling cp ./analisis.py sb:/tmp/
kling exec sb -- python3 /tmp/analisis.py       # la salida llega según sale
kling shell sb                                  # o una terminal interactiva dentro
kling cp sb:/tmp/resultado.json .
kling sandbox rm sb
```

`kling sandbox fork sb -n 3` ramifica un sandbox vivo en 3 copias independientes (pausa,
snapshot y N restauraciones) sin tocar `sb`, que sigue corriendo.

`kling shell sb` abre una terminal de verdad dentro, con `vim`, historial y Ctrl-C
interrumpiendo lo de dentro y no la sesión. `kling exec` termina con el código del
comando remoto, separa stdout de stderr, acepta stdin con `-i` y con `-timeout` mata al
grupo de procesos entero. Prepara una plantilla una
vez (`kling run -allow-exec`, instala lo que haga falta, `kling save`) y cada sandbox
creado con `-from` arranca con todo dentro, restaurado de un snapshot (tiempos: [`benchmarks.md`](benchmarks.md), en inglés).

`-ttl` es su vida y `-on-ttl` lo que pasa cuando se acaba: `remove` (por defecto) lo
destruye; `freeze` convierte el ttl en tiempo de inactividad, cada exec lo renueva, y el
siguiente tras vencer despierta el sandbox en ms. `kling sandbox renew sb -ttl 10m` lo
alarga. `kling sbx new`, el del gateway, tiene el defecto contrario (`freeze`;
`-on-ttl remove` para destruirlo), porque sus sandboxes están pensados para esperar
ociosos entre turnos de un agente.

La ejecución es **opt-in al arrancar**: viaja en la línea de comandos del kernel, que
solo escribe el host, y se congela con la memoria. Una microVM de servicio nunca la
tiene, y un snapshot sin ella no puede convertirse en sandbox. Guía:
[`docs/exec-sandbox.md`](exec-sandbox.md).

---

# Extensiones

`kling` es el único comando que tecleas. Lo que no es del núcleo de microVMs llega como
**extensión**: un ejecutable llamado `kling-<nombre>` que declara qué subcomandos añade.
`kling` lo descubre, lo enseña en `kling help` y en el completado de la shell, y le pasa
el control cuando tecleas uno de sus comandos — códigos de salida, señales y terminal
incluidos. Los comandos del núcleo ganan siempre.

Las extensiones oficiales viven en este repositorio y salen en cada release, con la
misma versión que el núcleo:

```sh
kling plugin install mcp        # servidores MCP bajo demanda (trae kling-bridge con ella)
kling plugin install sandbox    # sandboxes multiinquilino: gateway, plantillas, fondo precalentado
kling plugin ls                 # qué hay instalado, de dónde (ruta + sha256) y su estado
kling plugin disable ai         # apaga una sin desinstalarla; vale también para las incorporadas
kling completion install         # recarga el completado tras instalar una
```

`kling plugin install` baja `kling-<nombre>-<os>-<arch>` de la release que corresponde a
tu `kling`, **lo verifica contra el `SHA256SUMS` de la release antes de escribirlo**,
comprueba su manifiesto y lo deja en `~/.local/share/kling/plugins` (o en el primer
directorio de `$KLING_PLUGIN_PATH`). `@v0.13.0`, `-from https://…` y `-file RUTA` eligen
otro origen; `kling plugin rm <nombre>` la quita. Instalar una versión más vieja que la
instalada se rechaza (para volver atrás, quitarla antes); `kling upgrade` sí las baja a
la versión del núcleo. `ai` es una **extensión incorporada**
(`kling ai model`, `kling ai chispa`, el gateway de IA): vive dentro del binario de
`kling`, pero se lista, se documenta y se apaga igual.

Desde 0.14 los comandos de una extensión viven **bajo su nombre**: `kling mcp add`,
`kling mcp serve`, `kling db up`. Solo `connect` (de kling-mcp) y `sbx` (de
kling-sandbox, porque `kling sandbox` es del núcleo) están en primer nivel. Los verbos sueltos
que avisaban desde 0.18 se retiraron en 1.0 y salen con código 2 diciendo el nombre nuevo:
`kling mcp add`, `mcp search`, `mcp serve`, `mcp export`, `mcp memory`, `mcp migrate`,
`ai model`, `ai chispa`, `template rm`, `image`, `volume`, `sandbox`, `status -v`,
`machine resize`, `machine squeeze` y `machine secret`. `commit`, `snapshots` y `plugins`
se quedan para siempre, en silencio, como `save`, `template` y `plugin`.

## kling-mcp: servidores MCP bajo demanda

Coge cualquier servidor MCP de código abierto — de npm o de PyPI, hable stdio o
Streamable HTTP nativo — y conviértelo en un servicio que despierta bajo demanda desde un
snapshot dorado. Es para lo que se construyó kindling; vive en [`ext/mcp`](../ext/mcp).

```sh
kling plugin install mcp
kling mcp search filesystem
kling mcp add io.github.domdomegg/filesystem-mcp
kling connect -all -install all
```

Trae el catálogo, el puente stdio→HTTP, el gateway con sesiones, réplicas y modo efímero,
la entrada única `_all`, la reparación de tipos, la autocuración y la conexión con tu
agente de IA. Los números medidos de arriba se tomaron con ella. Su guía es
[`ext/mcp/README.es.md`](../ext/mcp/README.es.md).

Si vienes de v0.5 o anterior: el daemon migra en su sitio snapshots, catálogos, salud y
links; instala la extensión y todos los comandos que usabas siguen funcionando.

Dos comportamientos del gateway y del puente que conviene saber:

- **Con varios hosts** (`-hosts` / `mcp.hosts`), el router pregunta a todos los daemons a
  la vez qué servicios tienen y **recuerda la respuesta 5 s**: cada `call_tool` por
  `/mcp/_all` y cada POST sin sesión a `/mcp/<servicio>` ya no recorre los hosts uno
  detrás de otro. Si el servicio no está en lo recordado se relee enseguida (un
  `kling mcp import` recién hecho se ve sin esperar), pero nunca más de una vez cada
  100 ms aunque lleguen muchas peticiones a un servicio que no existe. Un host que deja
  de contestar conserva su última lista 30 s; pasado eso deja de ser candidato, como
  antes. A un servicio que aísla cada sesión no se le hace la sonda compartida (no
  despierta una instancia compartida que no debe tener).
- **El puente repone el hijo caliente.** Antes, solo la primera sesión tras restaurar
  adoptaba el proceso ya arrancado del dorado; las demás de la misma instancia pagaban
  el arranque del runtime entero. Ahora, en cuanto una sesión gasta el caliente (lo
  adopta o lo descarta), el puente lanza otro en segundo plano para la siguiente, con
  el entorno de MMDS, así que también sirve a las sesiones con secretos. Solo si queda
  plaza para otra sesión (el caliente ocupa lo mismo que una, y los procesos no pasan
  de `maxSessions`), uno a la vez y nunca en modo navegador. Un caliente con secretos
  no llega al dorado: un `/reset` lo cambia por uno con el entorno base.

## kling-sandbox: sandboxes multiinquilino

[`ext/sandbox`](../ext/sandbox) pone un gateway delante de `kling sandbox`: inquilinos con
token y cuotas, plantillas y un fondo de sandboxes precalentados que se reclaman en
milisegundos en vez de crearse. Trae también `kindling-operator`, que hace lo mismo desde
Kubernetes ([`docs/kubernetes.md`](kubernetes.md)).

```sh
kling plugin install sandbox
```

`kling sbx gateway` escucha en `127.0.0.1:8090`. Fuera del loopback no arranca sin TLS
(`-tls-cert`/`-tls-key`, o `sandbox.tls_cert`/`sandbox.tls_key`) o `-insecure-listen`,
que acepta a sabiendas que los tokens de los inquilinos viajen en claro (detrás de un
proxy que termina TLS). Detalles en [`ext/sandbox/README.md`](../ext/sandbox/README.md).

## Escribir una extensión

La versión de diez minutos está en [`docs/extensions.md`](extensions.md), alrededor
de [`examples/hello-extension`](../examples/hello-extension): un `main.go` con
`plugin.Main`, `go build -o ~/.local/share/kling/plugins/kling-hello`, y `kling hello`
funciona, con su ayuda, su completado y su clave de configuración.

Una extensión responde a `--kling-manifest` con un manifiesto JSON (nombre, versión,
versión mínima del núcleo, comandos, claves de configuración tipadas, ganchos para
`kling status` y `kling up`, unidades de systemd, ejecutables compañeros) y después recibe sus comandos. Habla con
el daemon solo por su API HTTP: las anotaciones de snapshots, un almacén clave-valor, los
constructores de imágenes con nombre y los ficheros dentro de imágenes están para que una
extensión nunca toque las tripas del daemon. Las extensiones en Go lo tienen todo en
`pkg/plugin`, `pkg/api`, `pkg/config`, `pkg/guest` y `pkg/scheduler`.

El protocolo está en [`docs/extensions.md`](extensions.md) y el API del daemon en
[`docs/api.md`](api.md).

---

# Almacenamiento

## Volúmenes: lo que sobrevive a la microVM

El overlay de cada máquina muere con ella. Un **volumen** es lo contrario: un fichero
ext4 en el host, enganchado como un disco propio — de `vdc` en adelante, hasta cuatro —
que persiste.

```sh
kling volume create notas -size 2G
kling mcp import notas-mcp -volume notas          # o: kling mcp add <servidor> ...
kling run -name apuntes -volume notas:/data       # o una microVM a mano
kling volume ls
```

```
NAME     LOGICAL   ON DISK   SNAPS   USED BY
notas    2.0G      4.0M      0       notas-a3f9
```

**Por qué un disco y no un directorio del host.** La petición natural es "monta
`~/notas` dentro". No se hace: Firecracker no tiene virtio-fs, y más importante, un
directorio del host montado en escritura le da al invitado — que se asume hostil — un
canal directo al sistema de ficheros del host. Eso tiraría por la borda justo la frontera
que justifica usar microVMs en vez de contenedores. El fichero es disperso, así que solo
ocupa lo que de verdad se escribe.

**Un volumen se declara al importar, no después.** Firecracker no puede añadir discos a
una VM restaurada, así que el dispositivo tiene que estar presente cuando se congela el
dorado. Un servicio importado sin volumen no puede ganar uno sin reimportar, y kling lo
dice exactamente así en vez de fallar dentro del invitado.

**Quién lo monta.** El puente, no el init de la imagen — así ninguna imagen base necesita
reconstruirse. Los puntos de montaje viajan en la línea de comandos del kernel
(`kling.volume=/data,/libs:ro`), lo que significa que el mismo dorado funciona con
volúmenes distintos.

**Un escritor, o muchos lectores.** No es una política, es física: ext4 no tolera dos
sistemas montándolo en escritura. Cada uno cachea metadatos que el otro no ve, y el
resultado es corrupción. Leer es otra cosa: si nadie escribe, los bloques no cambian. Así
que kling permite **un** escritor exclusivo **o** tantos lectores como quieras, y nunca
ambos a la vez.

La regla se aplica en el camino de arranque, no solo al borrar: quien monta un volumen es
tan peligroso como quien lo elimina. `kling volume rm` se niega mientras una microVM lo
tenga montado — borrar el fichero por debajo corrompería su sistema de ficheros — y un
`run` o un `import` que rompería la regla del único escritor se rechaza igual, nombrando
la máquina que lo retiene y, cuando leer basta, enseñándote el `-volume <nombre>:ro` que
sí funcionaría.

**Sobrevive a que maten la máquina.** Parar una microVM es matar el VMM, que desde el
punto de vista del invitado es indistinguible de un corte de luz. Por eso un volumen se
formatea **con journal** — a diferencia de los overlays, que son desechables — y por eso
el daemon pide al invitado que vuelque su caché a disco antes de matarlo. Sin lo primero,
el sistema de ficheros queda inconsistente y sin nada que reproducir; sin lo segundo,
pierdes justo lo último escrito. Cada arranque va precedido de un `e2fsck -p`, que en un
volumen sano cuesta milisegundos.

## Snapshots y vuelta atrás

Un volumen se puede copiar en un punto con nombre y devolver a él más tarde: antes de una
migración, antes de soltar a un agente sobre él, antes de actualizar el servidor que lo usa.

```sh
kling volume snapshot notas antes-de-migrar      # nombre opcional: hora UTC, 20260928-153012
kling volume snapshots notas
kling volume restore notas antes-de-migrar       # pregunta antes; -f para no preguntar
kling volume restore notas undo                  # marcha atrás: vuelve a lo que había
kling volume rm notas@antes-de-migrar            # borra un snapshot
```

**Receta de vuelta atrás.** Parar (o `kling rm`) lo que monta el volumen, restaurar y volver a
arrancar:

```sh
kling volume snapshot notas pre-upgrade
# ... la actualización sale mal ...
kling rm notas-a3f9                              # una congelada sigue teniéndolo montado
kling volume restore -f notas pre-upgrade
kling run -name apuntes -volume notas:/data
```

**Coherente sin congelar el sistema de ficheros.** No hay `fsfreeze` en caliente dentro del
invitado, así que la misma regla que decide quién monta decide cuándo una copia es segura: un
snapshot solo se toma sin nadie que **escriba** (los lectores no cambian ningún bloque), y un
restore solo sin nadie que lo use. Una máquina congelada cuenta: sigue teniendo el
volumen montado, con la caché de ext4 dentro de la memoria congelada. Mientras dura la copia el
volumen queda reservado igual que lo reserva una máquina que arranca, así que un `run` que
llegue a medias se rechaza con "being snapshotted" o "being restored".

**Restore guarda un undo.** Antes de sobrescribir, el contenido actual va al snapshot
reservado `undo`, así que un restore equivocado se deshace con otro. Solo se guarda el del
último restore. Hasta 16 snapshots por volumen, más `undo`; el recolector no los toca nunca.
`kling volume rm <vol>` se niega mientras haya alguno, y `-snapshots` se los lleva también.

**Lo que cuesta un snapshot depende del sistema de ficheros bajo `$KLING_ROOT`.** kling pide
primero una copia que comparta bloques y dice cuál obtuvo (`reflink`, `clone` o `copy`):

- **XFS** (creado con `reflink=1`, el defecto desde xfsprogs 5.1) y **Btrfs**: `cp --reflink`
  comparte los bloques, así que el snapshot es instantáneo y no ocupa nada hasta que el
  volumen diverge de él.
- **APFS** (macOS): `cp -c` usa clonefile, con el mismo efecto.
- **ext4**: no hay reflink, así que el snapshot es una copia completa, dispersa, de lo
  asignado. Antes de hacerla, kling comprueba que cabe: si se comería el suelo de disco libre
  (`KLING_MIN_FREE_DISK_MIB`) o el hueco hasta la marca alta del recolector, se niega con 507
  en vez de llenar el disco que necesitan todas las microVMs.

Los snapshots viven en `volumes/snapshots/<vol>/`, de root, con directorios `0700` y ficheros
`0600`: el VMM no los lee nunca, así que uno comprometido no puede reescribir el pasado al que
se vuelve. Todavía no hay `run -volume notas@snap`: se restaura y luego se monta.

## Clonar un volumen

```sh
kling volume clone notas notas-prueba            # un volumen nuevo que empieza como copia de notas
kling volume clone notas notas-prueba -copy      # en un sistema de ficheros que no clona: permite la copia completa
```

Un clon comparte bloques con el origen hasta que uno de los dos escribe (`FICLONE` en Linux,
`clonefile` en macOS), así que en XFS (`reflink=1`), Btrfs, APFS o ZFS 2.2+ con block cloning
tarda milisegundos sea cual sea el tamaño. En ext4 no hay nada que compartir: el daemon
contesta **409** y explica por qué; nunca copia si no pasas `-copy` (copia completa dispersa:
1 GiB de datos en 5,7-8,6 s en el disco ext4 del lab, lo mismo que un snapshot allí).
`kling status -v` enseña en la línea `clone:` qué directorios pueden clonar, averiguado
clonando de verdad un fichero de prueba en `volumes/`, `machines/`, `snapshots/` y `jails/`,
no deduciéndolo del nombre del sistema de ficheros.

Las reglas son las de un snapshot: el origen no puede tener **escritor** (una máquina
congelada cuenta), los lectores valen, y mientras dura el clon el origen no se puede montar
en escritura, restaurar ni borrar, y el nombre del destino queda ocupado. El volumen nuevo se
publica con `link(2)`, nunca con `rename`, así que uno creado con ese nombre entretanto no se
pisa. `volume ls` cuenta los bloques compartidos en los dos volúmenes. API:
`POST /volumes/{name}/clone` ([api.md](api.md)).

## Una biblioteca de paquetes compartida

Es lo que permite no duplicar las mismas dependencias en cada imagen:

```sh
kling volume create libs -size 2G

# la imagen con los instaladores, una vez:
kling image toolchain

# poblarla DENTRO de una microVM de un solo uso, que se destruye al terminar:
kling volume populate libs -- npm install --prefix /data --ignore-scripts lodash axios zod
kling volume populate libs -- pip install --target /data requests

# y consumirla desde tantas microVMs como haga falta:
kling mcp import mi-servicio -volume libs:/libs:ro
kling run -name otra -volume libs:/libs:ro
```

El modo viaja pegado al punto de montaje en la línea de comandos del kernel
(`kling.volume=/libs:ro`), así que el puente no puede leer uno sin el otro. Dentro se
monta con `MS_RDONLY` **y** `noload`: sin `noload`, ext4 intentaría reproducir el journal
al montar — que es una escritura — y varios invitados haciéndolo a la vez contra el mismo
fichero es precisamente la corrupción que el modo solo-lectura existe para evitar. El
disco va marcado como solo-lectura también en el propio Firecracker, así que la barrera
no depende de que el invitado se porte bien: escribir recibe `EROFS`.

**Instalar es ejecutar código de terceros**, así que `volume populate` lo hace dentro de
una microVM con el volumen montado en escritura y la destruye al terminar — en vez de en
un chroot en el host, que sacaría esa ejecución fuera de la frontera que justifica el
proyecto. La capacidad de ejecutar comandos la enciende el kernel (`kling.exec=1`) y solo
la pone el daemon, solo para esas máquinas: una microVM de servicio ni siquiera tiene esa
ruta registrada.

### Varios volúmenes en la misma microVM

Los dos usos naturales se estorbaban: un servicio quiere su propio almacenamiento en
escritura **y** la biblioteca compartida en solo lectura. `-volume` se puede repetir, y
el orden en que los escribes es el orden de los discos (`vdc`, `vdd`, …):

```sh
kling mcp import mi-servicio -volume data:/data -volume libs:/libs:ro
```

```
NAME     LOGICAL   ON DISK   SNAPS   USED BY
data     2.0G      97M       0       mi-servicio-1a98a4 (writing)
libs     2.0G      109M      0       mi-servicio-1a98a4, otra-mas
```

Cuatro es el techo, porque cada uno es un disco y los discos se nombran por letra.

**Cuánto se fía un volumen del disco (macOS).** Cada `fsync` del invitado llega por
defecto al disco físico (`F_FULLFSYNC`), y eso cuesta: 300 `fsync` en un volumen,
~1,7 s en un M4. Un volumen de escritura puede pedir menos al final de su `-volume`:

```sh
kling run -name dev -volume datos:/data:sync=barrier   # solo orden: ~0,1 s
kling run -name dev -volume cache:/cache:sync=none      # nada: ~10 ms
```

`barrier` (`F_BARRIERFSYNC`) garantiza el orden pero no espera a la caché del SSD: si
el Mac se cae, se pueden perder los últimos segundos escritos, no el sistema de
ficheros. **`none` no lleva nada al disco: si el Mac se cae (corte de luz, pánico), el
ext4 del volumen puede quedar roto**; solo para volúmenes de desarrollo que se pueden
tirar. Un cierre limpio del Mac no pierde nada en ningún modo. El modo es de la máquina
que lo pidió: sobrevive a `freeze`/`thaw` y a `stop`/`start`, pero no va en el dorado
(una réplica vuelve a `full` salvo que lo pida). En solo lectura no tiene sentido y se
rechaza. En Linux (Firecracker) se acepta y se ignora: sus discos ya no llevan los
flush del invitado al disco físico. Detalles y cifras en `docs/backend-hv.md`.

**El conjunto de discos queda fijado al congelar.** Firecracker no añade ni quita discos
en una VM restaurada — solo deja reapuntar cada uno a otro fichero — así que cambiar
cuántos volúmenes lleva un servicio significa reimportarlo, y kling lo dice exactamente
así en vez de fallar dentro del invitado.

### Los paquetes se encuentran solos

Con todo montado, el puente mira dentro de cada volumen y exporta `NODE_PATH` y
`PYTHONPATH` al servidor MCP:

| Qué contiene el volumen | Qué se exporta |
|---|---|
| `<vol>/node_modules` | `NODE_PATH=<vol>/node_modules` |
| `<vol>/*.dist-info` (`pip install --target`) | `PYTHONPATH=<vol>` |
| `<vol>/lib/python*/site-packages` (`pip install --prefix`) | esa ruta en `PYTHONPATH` |

Se calcula al arrancar y no al construir la imagen porque el punto de montaje se decide
al arrancar: un `NODE_PATH` horneado en la imagen empezaría a mentir en cuanto montaras
la biblioteca en otro sitio. Y se comprueba que el directorio exista antes de añadirlo —
un volumen de datos corriente no acaba en `PYTHONPATH`, porque un `json.py` que hubiera
dentro taparía el módulo de la biblioteca estándar y el fallo afloraría lejísimos de su
causa. Lo que la imagen ya trae instalado va **primero**: actualizar el volumen no debe
cambiar en silencio la versión que usa un servicio que ya funcionaba.

## Compartir una carpeta del host

`-share SRC:DST[:copy|ro|rw[:virtiofs]]` mete una carpeta del host dentro de una máquina
(`kling run` y `kling sandbox create`, repetible):

```sh
kling run -image toolchain -share ./repo:/work              # copy: una foto de solo lectura
kling -H ssh://lab run -share ./repo:/work                  # ... subida desde tu portátil
sudo kling config set daemon.share_roots /srv/code          # en el host del daemon, una vez
kling run -image toolchain -share /srv/code/app:/src:rw     # en vivo, lectura y escritura
```

- **copy** (por defecto): el CLI empaqueta la carpeta en un tar, el daemon revisa cada
  entrada y construye un ext4 de solo lectura que se engancha como un volumen. Vale con
  cualquier daemon, local o por SSH; lo que cambies después en tu lado no se ve.
- **ro / rw**: se sirve en vivo la carpeta *del host del daemon*. El agente del invitado
  habla FUSE él mismo y el daemon sirve cada operación a través de `os.Root`, así que nada
  sale de la carpeta — ni `..` ni un enlace simbólico. Lo que cambies en el host se ve en
  menos de un segundo; `ro` lo impone el daemon, no solo el montaje. Sobrevive a
  `freeze`/`thaw` y a reiniciar el daemon, y funciona con `egress none`. Solo se pueden
  compartir en vivo carpetas bajo `daemon.share_roots` (vacío por defecto).
- **:virtiofs** (solo kling-hv, en macOS): `-share /srv/code/app:/src:rw:virtiofs` sirve la
  carpeta viva por virtio-fs, sin pasar por el agente: los metadatos van 3-5× más rápido y la
  E/S ~2×, pero un cambio hecho en el host no despierta a los vigilantes del invitado
  (`node --watch`, vite): se ve al cabo de un segundo. Sin `:virtiofs`, FUSE como siempre;
  `KLING_HV_VIRTIOFS=1` en el daemon lo hace el defecto (`:fuse` lo quita para una carpeta) y
  `=0` lo prohíbe ([`docs/compartir.md`](compartir.md#kling-hv-virtio-fs)).

El invitado no puede crear enlaces simbólicos, enlaces duros ni nodos de dispositivo en una
carpeta viva (`npm install --no-bin-links` funciona), ve todo como de root, y una máquina
con carpetas no se puede convertir en snapshot. Las carpetas vivas pasan por la interfaz de
red del invitado, con un techo en Firecracker de 256 MiB/s por sentido (lo pide una máquina con
carpetas; las demás tienen `daemon.net_mibps`, 16 MiB/s por defecto). Diseño, límites y
modelo de amenaza: [`docs/compartir.md`](compartir.md).

## LLM pequeños bajo demanda (VON)

`kling ai model` sirve modelos *instruct* pequeños (SmolLM2-360M, Qwen2.5 0.5B y 1.5B; en el catálogo por defecto solo pesos Apache-2.0/MIT) desde microVMs
con `llama-server` de llama.cpp y su API compatible con OpenAI, congelados en un snapshot
dorado **después** de cargar y calentar el modelo:

```sh
kling ai model add von-smol -model smollm2-360m-instruct     # imagen + dorado, una orden
kling run -from von-smol -name smol-1                      # una réplica, el modelo ya en memoria
kling ai model ask smol-1 "What is a microVM?"               # respuesta + tokens/s
curl http://$(kling inspect smol-1 | jq -r .ip):8000/v1/chat/completions -d '{...}'
```

Pesos y llama.cpp van fijados por revisión y sha256. En Linux las réplicas de un dorado
comparten los pesos en la caché de páginas del host: cuatro réplicas de SmolLM2 midieron
**461 MiB de PSS** en total (suma de RSS 1715 MiB), ~12 MiB por réplica de más. En un Mac
(`vz`), una réplica da su primer token ~0,8 s después de `run -from` y genera a ~140 tok/s.
Cifras, la salvedad del laboratorio anidado y el plan de GPU: [`docs/von.md`](von.md).

## Chispa: un clasificador diminuto para decisiones pequeñas

`kling ai chispa` entrena y sirve un modelo lineal (palabras y bigramas hasheados más campos
estructurados; pesos int16; ~1 MB) para las decisiones que no merecen un modelo de
lenguaje: clasificar un evento, enrutar la petición de un agente, filtrar una entrada.
Corre en local, sin daemon, contesta en 1,5–6 µs sin reservar memoria y da los mismos
bits en amd64 y arm64. Cada predicción trae una probabilidad calibrada y la decisión
frente al umbral de su clase, `confident` o `escalate`, para que un gateway conteste con
Chispa y pase el resto a un modelo mayor.

```sh
kling ai chispa train -data train.jsonl -valid valid.jsonl -o eventos.chispa
kling ai chispa predict -model eventos.chispa -text "panic in the parser" -fields '{"service":"api"}'
```

Diseño y formato: [`docs/chispa.md`](chispa.md). Una evaluación honesta con 4 304
commits reales, incluido dónde dejan de valer los umbrales:
[`docs/CHISPA-EVAL.md`](CHISPA-EVAL.md). Chispa también se puede desplegar **serverless**,
una tarea por dorado congelado en su propia microVM despertada bajo demanda (el mismo
modelo que VON, más abajo): `kling ai chispa deploy`, cifras de thaw y rendimiento medidas en
[`docs/chispa-serverless.md`](chispa-serverless.md).

## Gateway de IA: muchos modelos listos, ninguno encendido 24/7

`kling ai serve` pone Chispa y VON detrás de una misma API, cada uno a lo suyo: **Chispa
clasifica, enruta y filtra** (dentro del proceso, microsegundos) y **VON genera**
(resúmenes, borradores, respuestas) desde réplicas que se descongelan con la primera
petición, se multiplican con la concurrencia y se vuelven a congelar al quedarse
ociosas (`pkg/scheduler`). `POST /v1/classify` y `/v1/decide` devuelven la etiqueta de
Chispa con `escalate: true` cuando duda, y quien llama decide; `POST /v1/generate` rellena
una plantilla por tarea; `/v1/chat/completions` y `/v1/models` son compatibles con
OpenAI, con streaming. Encadenarlos (una **cascada**: VON contesta lo que Chispa duda) es
opcional por tarea y **solo se activa si `kling ai eval` demuestra, con datos
etiquetados de esa tarea, que gana a Chispa solo** (prueba de McNemar, mismos modelos y
ajustes); si no, el gateway se niega salvo `escalate_force`. Escucha en un socket Unix
0600 por defecto y en TCP solo con `-listen` y token.

Una **tarea de intención** (`"intent"` en el registro) convierte una orden corta en una
intención con sus huecos con la misma idea por capas: plantillas exactas, luego Chispa y
un etiquetador Chispa-slots, luego un codificador de frases cuya capa enciende `kling ai
eval` (McNemar sobre la orden completa), y escala el resto. Lo que sabe el dominio
—plantillas, valores de los huecos, qué huecos necesita cada intención— sale de un
esquema JSON, o de un `intent.Domain` en Go que registra el programa que embebe
`internal/aigw`. Guía: [`docs/intent.md`](intent.md).

```sh
kling ai serve                                  # registro en ~/.config/kling/ai.json
kling ai test commit-type "fix crash when the cache is cold"
kling ai generate summarize "fix(parser): handle empty input"
kling ai eval commit-type -data test.jsonl -von qwen   # decide si escalate_to se activa
```

Medido en clasificación de commits (861 de prueba): Chispa solo acierta el 0,640 en 6 µs y
ninguna cascada llegó —Qwen2.5 0.5B 0,429, 1.5B 0,520, 3B 0,540—, así que la puerta las
rechazó todas. En un Mac, una generación con la réplica caliente contesta en 9 ms y con
la réplica congelada en ~1,5 s. Diseño, API, cifras y límites:
[`docs/ai-gateway.md`](ai-gateway.md).

### Ejemplo: triaje de fallos de CI

[`examples/ci-triage`](../examples/ci-triage/README.md) es un programa aparte que usa
el gateway: Chispa puntúa cada línea de un log de CI fallido (~1 µs por línea, 25 ms
por log por el gateway) y elige las pocas que explican el fallo; otro modelo Chispa
le pone categoría; VON (Qwen2.5-1.5B) solo lee ese trozo de ~400 tokens cuando Chispa
duda; una página local deja confirmarlo o corregirlo y exporta la etiqueta para
reentrenar. En 160 logs de LogChunks no vistos (Travis, CC BY 4.0) el trozo toca las
líneas anotadas a mano en el 70 % de los logs frente al 54 % de las últimas 30 líneas
y el 38 % de una regex de errores; la categoría es más difícil (Chispa 0,52, con VON
0,56, no significativo). En 34 fallos reales de GitHub Actions solo empata con la cola
del log (56 %): un CI nuevo necesita sus propias etiquetas.
[`docs/CI-TRIAGE-EVAL.md`](CI-TRIAGE-EVAL.md).

## Demo: una habitación con modelos serverless

[`examples/domotica`](../examples/domotica/README.md) es una aplicación aparte que
*usa* kindling: una página web con una habitación simulada (luces, termostato,
persianas, tele, altavoz, cerradura, alarma, ventilador, enchufe) que se maneja
con órdenes de voz como texto, en español o inglés. Cada orden pasa por el gateway de IA
—el de kindling, que el programa de la demo embebe con el dominio de la habitación
(`kindling-domotica gateway`), como tarea de intención—: las plantillas de la demo y el modelo rápido Chispa contestan en su
proceso en microsegundos; lo que dudan va a un codificador de frases y luego a un
LLM pequeño (Qwen2.5-1.5B con salida JSON restringida por un esquema y validada
contra la taxonomía de la habitación), cada uno en una microVM que la orden
descongela y que se congela otra vez al quedarse ociosa. La página enseña qué
capa decidió, con qué confianza y en cuánto, si su microVM se descongeló (y en
cuánto) y las microVMs de cada capa (despiertas o congeladas, memoria). La capa 4
solo se enciende donde su evaluación muestra que gana a «escalar y no hacer
nada»: con el 1.5B, en lo que el modelo rápido duda (31 órdenes más de MASSIVE
bien, ninguna acción fuera de ámbito), no en todo (actuaría en el 1,5 % de la
charla que no es para la habitación). Guía: [`docs/demo-domotica.md`](demo-domotica.md).

```sh
make domotica                                         # compila ./kindling-domotica (ni se instala ni se publica)
./kindling-domotica gateway -config examples/domotica/ai.json &   # con las rutas y dorados de tu host
./kindling-domotica room                              # http://127.0.0.1:8088/
./kindling-domotica decide "pon la luz del salón en azul"          # capas 1-2 en el proceso, sin daemon
```

## Una Postgres por microVM: `kling db`

`kling db` (la extensión `kling-db`) da a un agente o a un test su propia Postgres 16, con
datos, en milisegundos. Una **copia** es una microVM nacida de un snapshot dorado con
Postgres ya caliente; cada una tiene su propia contraseña, y al agente se le puede dar un
rol de solo lectura:

```sh
kling db golden -script scripts/db-golden.sh build -template crm-demo pg   # la plantilla, una vez
kling db up pg -name t1                       # una copia lista, con su propia contraseña
kling db connect t1 -psql                     # una sesión psql desde el host
kling db fork t1 -n 4                         # 4 copias de t1 tal como está ahora, todo o nada
kling db branch hook install                  # una copia por rama de git, que cambia con el checkout
kling db doctor t1                            # hallazgos de seguridad (sale con 1 si hay alguno)
kling db tenant-check t1                      # ejercita RLS: cada inquilino ve solo sus filas
kling db ask t1 "¿cuántos clientes hay por país?"   # un modelo escribe la SQL; tú la confirmas; solo lectura
kling db ask-web t1                           # lo mismo en una página web local (loopback, URL con token que vale mientras dura)
kling db diff t1 t2                           # qué cambió entre dos copias: esquema y filas, sin datos
kling db class -n 30 -prefix student pg       # una copia por alumno; class reset / ls / rm
kling db report add weekly -golden pg -every 1w -question "clientes nuevos esta semana"   # lánzalo desde cron
kling db env up shop-app -golden pg           # app + base como grafo (Linux); la app nunca ve la contraseña
kling db clone -mask mask.yaml -golden shop-masked -password-stdin \
  'postgres://readonly@db.prod.example.com:5432/shop'   # una copia enmascarada de producción
```

Un agente de **otra** microVM puede compartir una copia por el proxy de credenciales
(`kling db attach`; en macOS, por el broker de enlaces del daemon) sin ver nunca la
contraseña. También hay plantillas MariaDB (`up`, `fork`, `connect`, `rotate`, `doctor`,
`audit`: [docs/mysql.md](mysql.md)), y `kling db doctor -url` revisa una Postgres que
ya tienes, con TLS verificado por defecto. Plantillas, roles, `rehearse`,
`snapshot`/`undo`, `audit` y el resto: [docs/db.md](db.md); preguntas en lenguaje
natural: [docs/db-ask.md](db-ask.md); las plantillas de Postgres congeladas:
[docs/db-golden.md](db-golden.md). Para apuntar a un agente a una base que ya tienes
(Docker, LAN/VPC, Neon, Supabase, RDS —probado contra un RDS real—), mira
[Claves que el invitado nunca ve](#claves-que-el-invitado-nunca-ve-el-proxy-de-credenciales)
y [docs/postgres.md](postgres.md).

## Grafos: un entorno entero en un fichero

`kling graph` levanta como una unidad una app, una base y una caché descritas en un
fichero YAML o JSON: máquinas con nombre y las **aristas** que dicen quién llega a quién.
Un nodo solo alcanza a otro por una arista declarada (`web` llega a `api` en
`api.graph`), y una arista de tipo `credential` pone la contraseña de Postgres por el
proxy, de modo que el nodo que tiene la conexión nunca la ve. El grafo entero se congela,
se guarda en un instante consistente y se ramifica en N copias vivas que no se ven entre sí:

```sh
SHOP_PG_PASS=... kling graph up tienda.yaml       # crea el grafo y arranca los nodos eager
kling graph ls                                    # estado, nodos, aristas y generación
kling graph audit tienda -since 10m               # las conexiones por aristas, en una línea de tiempo
kling graph snapshot tienda -name t0              # una plantilla por nodo, todas del mismo instante
kling graph fork tienda -n 3                      # 3 grafos nuevos desde este instante
kling graph freeze tienda ; kling graph thaw tienda
kling graph rm tienda
```

Formato del fichero, campos de los nodos y límites: [docs/grafos.md](grafos.md); el
diseño: [docs/grafos-diseno.md](grafos-diseno.md).

## Discos copia al escribir

Crear una instancia desde un snapshot dorado (`kling run -from`, `kling sandbox fork`, el
gateway despertando un servicio) antes copiaba entero su disco overlay. Con `daemon.cow`
el overlay es un **clon por reflink**: un fichero propio que comparte los bloques del
dorado hasta que uno de los dos escribe, así que el coste de la copia deja de depender del
tamaño del disco y cada instancia sigue teniendo un disco independiente.

```sh
kling config set daemon.cow auto            # auto (defecto) | reflink-store | off
sudo systemctl restart kling                # se lee al arrancar el daemon
kling status -v                             # el modo en uso, en la línea «disk clones»
```

`auto` usa reflink nativo si la raíz de datos es XFS o Btrfs, cae a un almacén propio
(XFS montado por loop) si el host puede tenerlo, y a la copia completa si no, con un
aviso en el log y en `kling doctor`. Modos, dimensionado y medidas: [docs/cow.md](cow.md).

## Qué persiste y qué no

Conviene tenerlo claro, porque no es obvio:

| | Sobrevive |
|---|---|
| Estado de un servicio **efímero** | nada: la microVM muere tras cada acción |
| Estado de un servicio **persistente** | congelados y descongelados de SU instancia |
| | pero **no** a que esa instancia se borre |
| Disco de un servicio persistente, **entre sesiones** | compartido: la sesión siguiente ve lo que escribió la anterior |
| | salvo que el servicio aísle las sesiones (`isolation session`): cada una tiene su disco, que desaparece al acabar la sesión |
| Un **volumen** | a todo: stop, rm, reimportar — es un ext4 con journal en el host |
| Imagen base y snapshot dorado | a todo: son ficheros en el host |

Un servicio persistente conserva su contenido mientras viva su instancia; la instancia se
congela al quedar ociosa y vuelve intacta. Pero si esa instancia se borra — limpieza
manual, `kling rm`, reinstalar el servicio — el estado de su **overlay** se va con ella.

**Las sesiones de un servicio persistente comparten ese overlay.** Cada sesión MCP tiene su
propio proceso del servidor, así que la memoria es de cada sesión, pero todas escriben en el
mismo disco: un fichero que una sesión deja en `/tmp` o en el directorio de datos del
servidor sigue ahí para la siguiente. Es lo que quiere un servicio como `memory` (su grafo
es de todos) y es el valor por defecto. Para un servicio que usan clientes que no deben
verse entre sí, dale **a cada sesión su propia microVM**:

```sh
kling mcp isolation notas session     # o: kling mcp import notas ... -isolation session
```

Cada sesión nueva se restaura del snapshot dorado con su propio overlay (medido en el lab
x86: ~10 MiB de RAM y 0,3 MiB de disco despierta, y un primer `initialize` de 70 ms frente a
765 ms de una sesión nueva en una instancia ya despierta). Se congela con la sesión dentro y
vuelve a la misma máquina. Cerrar la sesión, dejarla sin uso `-session-ttl` (30 min) o parar
el gateway destruye la máquina y su overlay. Los volúmenes siguen compartidos a propósito,
así que un servicio con un volumen de escritura no puede aislar sesiones: un volumen tiene
un solo escritor. Diseño, costes y límites:
[`docs/aislamiento-por-sesion.md`](aislamiento-por-sesion.md).

Para datos que deben sobrevivir a todo, dale al servicio un
[volumen](#volúmenes-lo-que-sobrevive-a-la-microvm) al importarlo, o apunta las
herramientas al [servicio de memoria enlazado](../ext/mcp/README.es.md#traer-tu-propio-servicio-de-memoria)
compartido por todas.

---

# Rendimiento y densidad

## Coste en disco

La imagen base **no se copia**: se monta en solo lectura y la comparten todas las
microVMs. Cada máquina solo carga con su propio overlay disperso, montado con overlayfs
por `/sbin/overlay-init` dentro del invitado.

| | |
|---|---|
| Imagen base `min` (Alpine), compartida | **17 MB**, una vez |
| Imagen base `default` (Ubuntu), compartida | 386 MB |
| Por máquina en marcha | **~0,4 MB** (8 MB antes de marcar las tablas de inodos a cero al formatear) |
| Por máquina `frozen`, imagen `min` | **~35 MB** |
| Por máquina `frozen`, imagen `default` | ~82 MB |

Antes de los overlays, cada máquina copiaba los 800 MB completos: tres máquinas costaban
2,4 GB; ahora cuestan 386 MB + 25 MB.

**Una máquina `frozen` no consume RAM.** `freeze` mata el proceso de Firecracker; lo que
queda es un fichero. Su coste es disco, no memoria.

Firecracker vuelca la memoria entera al congelar, pero casi todo son páginas a cero.
kindling las perfora con `fallocate --dig-holes`: el kernel devuelve ceros al leer un
agujero, que es exactamente lo que había, así que el restore ni se entera.

**256 MB → 81 MB, y el `thaw` sigue tardando milisegundos.**

### Qué determina ese coste

Dos mediciones que deberían guiar cualquier optimización futura:

| RAM asignada | Coste congelada |
|---|---|
| 512 MiB | 86 MB |
| 256 MiB | 81 MB |
| 96 MiB | 80 MB |

**Asignar más RAM es casi gratis** una vez el fichero es disperso: lo que se guarda es el
working set real, no la RAM reservada. Bajar `-mem` no es la palanca.

La palanca es lo que arranca dentro:

| Invitado | Coste congelada |
|---|---|
| Ubuntu 24.04 + systemd | 82 MB |
| Alpine sin systemd (imagen `min`) | **35 MB** |

Casi la mitad del coste era userspace de Ubuntu que una herramienta efímera no toca
nunca. `scripts/70-build-minimal-image.sh` construye la imagen `min`: Alpine con
`/sbin/overlay-init` y sin gestor de servicios, arrancando directo en `/entrypoint`.

## Imágenes por capas: una base por familia de runtime

Una imagen monolítica de servicio copia la base entera — y en un servicio node, ~130 MiB
son nodejs+npm repetidos idénticos en cada imagen. Las imágenes por capas lo separan:
**una base compartida de solo lectura por familia de runtime + una capa de servicio
pequeña de solo lectura (solo el delta) + el overlay por máquina que ya existía** — el
mismo modelo de las imágenes OCI, construido con whiteouts de overlayfs.

```sh
sudo BRIDGE=<ruta> ./scripts/70-build-minimal-image.sh node     # base con nodejs+npm
sudo BRIDGE=<ruta> ./scripts/70-build-minimal-image.sh python   # base con python3+pip

kling mcp add <servidor>              # elige la base 'node'/'python' solo
kling mcp add <servidor> -base min    # fuerza la base mínima (capa estilo monolítico)
```

El parque real, reimportado por capas sobre la base `node`:

| servicio | antes | después |
|---|---|---|
| context7 | 129 MiB | 39 MiB |
| everything | 134 MiB | 39 MiB |
| fetch | 164 MiB | 77 MiB |
| filesystem-mcp | 135 MiB | 36 MiB |
| memory | 139 MiB | 37 MiB |
| sequentialthinking | 128 MiB | 38 MiB |
| wikipedia-mcp-server | 471 MiB | 54 MiB |
| **total** | **1300 MiB** | **320 MiB** + 113 de base compartida |

**Un 67% menos de disco**, catálogos idénticos, arranque y thaw sin cambios. El puente va
horneado en la base, así que actualizarlo es **un** fichero (`kling mcp refresh-bridge min`)
en vez de N. El diseño completo, mediciones y trampas: [`docs/three-layers.md`](three-layers.md).

`kling image ls` enseña la columna `BASE` y cuenta cada base una vez en el total;
`kling image rm` se niega a retirar una imagen que sea base de otra capa, respalde un
dorado o tenga una máquina viva.

## Densidad: por qué el snapshot dorado lo cambia todo

Un snapshot dorado es un artefacto **de una imagen, no de una máquina**: congelas una vez
y N instancias restauran del mismo fichero. Como Firecracker lo **mapea** en vez de
reservar memoria anónima, el kernel comparte esas páginas entre todas las instancias y
cada una solo paga lo que escribe.

Medido instanciando de una en una y mirando la RAM del sistema:

| | 10 desde un dorado | 10 en frío |
|---|---|---|
| RAM total añadida | **+68 MiB** | +824 MiB |
| Por máquina | **6,8 MiB** | 82 MiB |
| Tiempo por máquina | una restauración (milisegundos) | un arranque completo (segundos) |

**12x de densidad.** La prueba de que las páginas se comparten está en el hueco entre dos
números: la suma de RSS de los diez procesos daba 258 MiB, pero la RAM del sistema solo
subió 68 MiB. Los 190 MiB de diferencia son páginas compartidas que cada proceso cuenta
como suyas.

Llevado más lejos en una prueba de estrés sobre un host de 4 GB: **142 microVMs
simultáneas en 3,9 GB**, con la memoria libre plana mientras el PSS total crecía — y un
rechazo determinista y explicado en la 143 en vez de un OOM. Detalles en
[`docs/auditoria-estabilidad-2026-08.md`](auditoria-estabilidad-2026-08.md).

Si lo que buscas es densidad, hay además una palanca opt-in del lado del host: **zram**
(swap comprimido en RAM) para las páginas anónimas que divergen entre copias — guía
medida en [`docs/densidad-zram.md`](densidad-zram.md).

## Devolver la RAM: squeeze, top y /metrics

```sh
kling top                # PSS por microVM y del host; -watch 2s para refrescar
kling machine squeeze <ref>...   # globo: reclama la memoria libre del invitado para el host
```

`kling top` informa de **PSS**, no RSS — con instancias copy-on-write, el RSS cuenta la
misma página compartida N veces y exagera el uso una barbaridad. El gateway expone además
`/metrics` con la misma contabilidad, incluido el `mem.file` compartido.

`kling machine squeeze` infla el dispositivo balloon dentro de un invitado en marcha para que las
páginas que no está usando de verdad vuelvan al host — útil tras el pico de arranque de
un servicio, cuando su régimen permanente es mucho menor que su pico.

En Firecracker, una máquina arrancada en frío cuya imagen declara sonda de listo lo hace
sola una vez, al pasar la sonda: infla el globo hasta todo lo disponible y lo desinfla,
así que lo que vuelve al host es la caché de página del arranque. Medido en el
laboratorio (512 MiB): Postgres en reposo de 167 a 89 MiB de RSS (99 MiB a los 30 s),
nginx de 65 a 60 MiB. `KLING_SQUEEZE_ON_READY=0` lo apaga. Además el globo pide el
informe de páginas libres (Firecracker 1.14+, kernel con `CONFIG_PAGE_REPORTING`): lo que
el invitado libera vuelve al host solo, sin apretar; `KLING_FREE_PAGE_REPORTING=0` lo
apaga.

Tras dos minutos sin uso, el daemon le pide al invitado que suelte su caché de página y el
informe devuelve esas páginas al host (Postgres, 256 MiB: de 83 a 37 MiB de memoria propia).
Si la swap del host es zram, el resto va también allí. `kling config set daemon.idle_reclaim
on` usa cualquier swap y `off` apaga las dos cosas; `KLING_IDLE_RECLAIM_AFTER` cambia los dos
minutos. Las imágenes de un kling anterior necesitan antes `kling image refresh`. Una máquina
con poco tráfico en un puerto publicado también cuenta como ociosa.

En Linux con jailer, el daemon deja un VMM lanzado y vacío para la siguiente máquina (unos
2 MiB; se cierra a los dos minutos sin uso). `KLING_SPARE_VMM=0` lo apaga.
`KLING_THAW_SPARE=1` hace lo mismo con cada máquina congelada, hasta 16
(`KLING_THAW_SPARE_MAX`): el thaw tarda unos 2 ms menos, a cambio de unos 2 MiB por cada una.
Viene apagado.

```sh
kling run -image toolchain -mem 512 -mem-max 2048 -name trabajo
kling machine resize trabajo -mem 1536   # sube o baja, sin reiniciar
```

Firecracker no puede añadir memoria a una VM en marcha, así que la elasticidad funciona
al revés: la máquina arranca con el techo y el globo retiene la diferencia. Medido en el
laboratorio, la memoria disponible del invitado pasó de 399 a 1.398 MiB y bajó a 270 MiB
sin reiniciar. El daemon, además, aprieta los globos por su cuenta antes de rechazar una
máquina nueva por falta de memoria.

## Despertares más rápidos: hijo caliente · bundle · techo de CPU

Tres palancas medidas, del trabajo de rendimiento de v0.3–v0.4:

- **El hijo caliente** (por defecto, [ver commit](#snapshots-dorados)): el dorado se
  congela con el runtime ya arrancado. El despertar y una ráfaga de llamadas
  concurrentes salen mucho más baratos (cifras: [`benchmarks.md`](benchmarks.md)).
- **El veredicto de integridad se recuerda.** Un dorado es inmutable desde que se
  congela; hashear su overlay de 512 MiB en cada instanciación era el 67% del despertar.
  Se verifica una vez por vida del daemon (y se re-verifica si cambian tamaño o fecha).
- **En Mac/arm64**: `kling mcp add -bundle` (esbuild, 1205 ficheros → 1) y
  `kling mcp import -cpu-pct 100` se acumulan para llevar un `initialize` en frío de
  ~16 s a ~2,5 s. El desglose está en [`docs/mac-arm64.md`](mac-arm64.md).

Para los servicios populares, `kling mcp serve -keepwarm N` mantiene caliente la instancia
primaria de los N servicios persistentes más usados, sacando el arranque en frío del
camino crítico del todo.

---

# Seguridad

El invitado es código de terceros: asúmelo hostil. El modelo de amenaza completo —
incluido **lo que no está resuelto** — está en [SECURITY.md](../SECURITY.md).

## Aislamiento

| Barrera | Cómo |
|---|---|
| Daemon inalcanzable por red | Solo socket Unix; acceso remoto exclusivamente por SSH |
| VMM sin privilegios | `setpriv` a un usuario de servicio: **CapEff 0**, `no_new_privs`, solo el grupo `kvm` |
| Sin acceso a la LAN | Egress `none` por defecto; con `internet`, las redes privadas siguen bloqueadas |
| Sin degradar a los vecinos | 128 MiB/s de disco y 16 MiB/s de red por máquina (`daemon.net_mibps` o `KLING_NET_MIBPS`, hasta 10240; 256 en una máquina con carpetas; solo Firecracker, se lee en cada arranque en frío sin reiniciar el daemon, y las copias de un dorado conservan el límite congelado en él); cgroup de CPU por máquina; tope de 256 |
| Sin claves repetidas | virtio-rng + `CONFIG_VMGENID`: el invitado resiembra al restaurar |
| Sin secretos en snapshots | los secretos se inyectan vía MMDS (comunes a todas las sesiones de la máquina), solo en la máquina viva |

Verificado **desde dentro del invitado**, que es la única medición que cuenta:

```
RESULT 192.168.2.100:   BLOCKED        (host Proxmox)
RESULT 192.168.2.1:     BLOCKED        (router de casa)
RESULT 10.10.10.1:      BLOCKED        (túnel WireGuard)
RESULT 169.254.169.254: BLOCKED        (metadatos de cloud)
RESULT 1.1.1.1:         REACHABLE
```

## Egress: none, internet, o una allowlist de dominios

```sh
kling run -egress none                          # por defecto: responde a quien la invoca, no inicia nada
kling run -egress internet                      # sale a internet, nunca a rangos privados
kling run -egress allowlist -allow api.github.com,pypi.org
```

El tercer modo es **fail-closed**: solo salen los dominios declarados, resueltos
dinámicamente (DNS → ipset), y todo lo demás — incluidos todos los rangos privados —
sigue bloqueado. Un valor de egress desconocido es un **error**, no una caída al modo más
permisivo. La política viaja con el snapshot del servicio, así que un servicio curado o
reimportado la conserva.

Cada dominio permite también todos sus subdominios (`github.com` deja `api.github.com`),
así que no hay comodines: `*.github.com` es un error que dice qué escribir. Tampoco valen
IPs (se abre lo que resuelve el DNS) ni nombres con acentos sin pasar a punycode
(`xn--...`). Antes estas entradas se aceptaban y no casaban nunca: el invitado recibía
`REFUSED` sin más pista; ahora `run`, `sandbox` y `graph up` las rechazan. Un dominio de
primer nivel suelto (`com`) abre todo lo que cuelga de él. En Linux, las IPs que el daemon
siembra al arrancar caducan como mucho en una hora, como las que aprende del DNS: una IP que ya
no es del dominio no se queda abierta para siempre.

### Linux con Docker: la política del FORWARD

kindling solo **añade** reglas `DROP` al `FORWARD` del host (las barreras de las redes
privadas); lo demás que sale de las máquinas cae en la política de esa cadena. Docker la
pone en `DROP` al arrancar, y entonces las máquinas con `-egress internet` o `allowlist`
arrancan, contestan a `exec` (eso va por `INPUT`) y no salen a ningún sitio, sin error.
`kling doctor` y `kling up -check` lo detectan (línea `FORWARD policy`; leer las reglas
pide root) y el daemon lo deja en el log una vez al arrancar. El arreglo, con el daemon ya
arrancado para que quede **detrás** de sus barreras:

```sh
sudo iptables -A FORWARD -i vh-+ -s 172.30.0.0/16 -j ACCEPT
sudo iptables -A FORWARD -o vh-+ -d 172.30.0.0/16 -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT
```

Para que sobrevivan a un reinicio, guárdalas con la herramienta de la distro
(`iptables-persistent`, firewalld…). No pongas la política en `ACCEPT`: abriría también el
reenvío de las redes de Docker.

También puedes arrancar el daemon con `KLING_FORWARD_CHAIN=1`: guarda sus barreras y esas dos
reglas `ACCEPT` en su propia cadena `KINDLING-FWD`, a la que salta desde el principio de
`FORWARD`, y la repone si una recarga del cortafuegos la vacía.

El egress `allowlist` necesita además `ipset` en el host; sin él el daemon avisa al arrancar y
`kling egress set -egress allowlist` falla.

## Secretos que nunca tocan un snapshot: MMDS

Un snapshot congelado es un fichero en disco que sobrevive a la máquina — el sitio
equivocado para una clave de API. Los secretos se inyectan en la microVM **viva** a
través del MMDS de Firecracker (el servicio de metadatos de la microVM):

```sh
kling machine secret <ref> -f store.json     # o el JSON por stdin
```

El almacén lleva **solo variables comunes**; se comparten con todas las sesiones. Una
máquina que ha recibido secretos **ya no puede congelarse** — se impone, no se aconseja
— así que ningún secreto acaba dentro de un fichero de snapshot.

**Los secretos por sesión están retirados** (el id de sesión se elige dentro del invitado,
así que todas las sesiones verían todos los secretos). Usa **credenciales de plantilla**
en cambio para secretos compartidos, o usa el **proxy de credenciales** para aislamiento
de claves.

Lo que MMDS no evita: el código de dentro **lee** el secreto (el servidor MCP corre como
root en su microVM) y puede sacarlo por un dominio permitido. Para una clave de API hay
algo mejor.

## Claves que el invitado nunca ve: el proxy de credenciales

Aislar el proceso no limita lo que se hace con la clave que se le entrega. Con
`-egress allowlist`, la clave puede quedarse en el daemon:

```sh
kling run -image toolchain -name pagos -egress allowlist -allow example.org
kling machine credential pagos -domain api.stripe.com -env STRIPE_API_KEY -f clave.txt
```

El invitado recibe en `STRIPE_API_KEY` un **marcador** (`kling-cred-…`), no la clave. Su
resolver contesta `api.stripe.com` con la IP de un proxy del host; el SDK habla
`http://api.stripe.com` (sin TLS hasta el proxy, por el veth local) y el proxy cambia el
marcador por la clave —en las cabeceras (también dentro de `Authorization: Basic`), en la
query y en el cuerpo, sea del tamaño que sea y venga en flujo o no—, sale por HTTPS
verificando el certificado y quita la clave de cualquier eco en la respuesta. Sin MITM: el
invitado no confía en ninguna CA nuestra. Un cuerpo que tras la sustitución sigue por debajo
de 1 MiB sale desde memoria con su `Content-Length`. Uno mayor sale chunked si el invitado
lo mandó chunked (no hay longitud que prometer de todos modos); si el invitado declaró
Content-Length, se derrama a un fichero temporal privado y se reenvía con el
`Content-Length` exacto de ese fichero, porque hay proveedores de API que no aceptan una
subida chunked.

Además, la clave se puede limitar a las peticiones para las que existe. `-allow-request`
(repetible) recibe `MÉTODO /ruta`; `*` casa dentro de un segmento de la ruta y un `/**`
final casa cualquier resto. Cualquier otra petición a ese dominio recibe un 403 del proxy,
antes de leer el cuerpo o de abrir conexión con el proveedor:

```sh
kling machine credential pagos -domain api.stripe.com -env STRIPE_API_KEY -f clave.txt \
  -allow-request 'GET /v1/balance' -allow-request 'GET /v1/charges/*'
```

El método tiene que coincidir exactamente (`GET` no incluye `HEAD`). La ruta se compara
después de decodificarla y pasarla por `path.Clean`, así que `/v1/../admin` es `/admin`, y
al proveedor le llega esa ruta limpia, la misma que se comprobó. La query no se compara, y
una entrada no puede fijar parámetros de query. Sin `-allow-request` se permite toda
petición al dominio, como antes. La lista va con la clave: al rotar una clave hay que
volver a pasar `-allow-request`, o la nueva queda sin restricciones (el CLI dice cuál de
los dos casos aplica). `kling template credential` acepta el mismo flag.

Con `-allow-request` el proxy quita además las cabeceras con las que algunos proveedores (o el
marco sobre el que corren) cambian el método o la ruta: `X-HTTP-Method-Override`,
`X-HTTP-Method`, `X-Method-Override`, `X-Original-URL`, `X-Original-Method` y `X-Rewrite-URL`.
Lo comprobado es la línea de petición; con ellas el proveedor ejecutaría otra operación.

Con `-allow-request` de por medio, una petición cuya ruta CRUDA sea ambigua —una barra o un
punto codificados (`%2F`, `%5C`, `%2E`), una barra invertida literal, una barra doble, un
parámetro de ruta con `;`, o un segmento `.`/`..` sin decodificar— recibe un 403 sin
normalizarla ni compararla: el proveedor es libre de leer esa ruta cruda de otro modo que
`path.Clean`, y equivocarse firmaría una petición para una ruta que nunca se llegó a
comprobar. Sin `-allow-request` esta comprobación no se hace.

Los streams pueden durar mucho. El proxy no tiene un plazo total, solo tres límites: 60 s
para las cabeceras de la respuesta, 120 s de **inactividad** (cualquier byte en cualquier
sentido lo renueva) y un techo de 15 min por petición. Un LLM que emite SSE durante cinco
minutos pasa. Uno que se atasca, o un invitado que gotea bytes para ocupar una plaza, se
corta, y quien estaba al otro lado ve un error, no una respuesta que parece completa.

Una imagen de Docker con un servicio supervisado (Hindsight, una API) lee su entorno una
sola vez, al arrancar. El marcador entra en el entorno de la máquina en cada `kling start`,
así que con el servicio ya en marcha basta con parar y arrancar la máquina después de
añadir la credencial (`kling stop` y `kling start`, con las `-e` de siempre: la variable
de la credencial no se pide).

```sh
kling run -image hindsight -name memoria -egress allowlist -allow api.minimax.io -e ...
kling machine credential memoria -domain api.minimax.io -env HINDSIGHT_API_LLM_API_KEY -f clave.txt \
  -allow-request 'POST /v1/chat/completions'
kling stop memoria && kling start memoria -e ...     # el servicio arranca con el marcador
```

El marcador no es un secreto: la capacidad es estar dentro de la red de esa máquina, no
conocer la cadena. Por eso una máquina con credenciales **sí se congela**, despierta con
ellas, y sobreviven a un reinicio del daemon: viven cifradas en el directorio de la
máquina (AES-256-GCM con una clave derivada de `secrets/snapshot.key`, solo de root),
nunca en `state.json`, en eventos ni en un snapshot. Repetir `-env` con otra clave la
rota; el marcador se conserva y el proceso no tiene que reiniciarse.

Cada petición que pasa por el proxy, y cada rechazo, queda anotada en un registro de la
máquina (0600, rotado a 4 MiB guardando 3 generaciones —`daemon.credaudit_max_mib`,
`daemon.credaudit_generations` o `KLING_CREDAUDIT=MIB:GENS`—; en Linux en `<root>/audit/<id>.jsonl`, donde el VMM no
llega; en macOS en el directorio de su proxy aparte, `credproxy/credaudit.jsonl`, donde el
VMM no escribe):

```sh
kling machine audit pagos            # TIME METHOD HOST PATH STATUS CREDS MS RESULT
kling machine audit pagos -denied -since 1h
kling machine audit pagos -f -json   # seguir, un registro JSON por línea
```

Registra el método, el host, el estado, qué credenciales se sustituyeron, los bytes, la
duración y si la política la denegó. Nunca la clave, el marcador, las cabeceras, los
cuerpos ni la query (solo si había una), y la ruta se enmascara: un segmento que lleve un
marcador o cualquier forma de una clave pasa a `:cred`, y un identificador largo y opaco a
`:tok`. Funciona con máquinas en marcha, congeladas y paradas.

Para un servicio MCP nadie está delante para entregar la clave a cada réplica que el
gateway despierta. Se ata a la plantilla: cada instancia que nace de ella recibe su propio
marcador al arrancar, antes de la primera sesión (el puente lee MMDS al lanzar cada una):

```sh
kling mcp import stripe -egress allowlist -allow api.stripe.com
kling template credential stripe -domain api.stripe.com -env STRIPE_API_KEY -f clave.txt
```

Reimportar (`kling mcp import -force`, `kling mcp heal`) o `commit -replace` las conserva;
`kling template rm` las borra con la plantilla, y una nueva con el mismo nombre nace sin
credenciales.

Lo mismo vale para una **contraseña de Postgres**. El invitado conecta en claro al nombre
de la base con el marcador como contraseña; el proxy entra en el servidor real con la
contraseña real, por TLS verificado (SCRAM-SHA-256, `-PLUS` si se ofrece):

```sh
kling machine credential pagos -type postgres -domain db.example.com -user app \
  -database appdb -env PGPASSWORD -f db-password.txt     # -ca-file ca.pem para una CA privada
# dentro: psql "host=db.example.com user=app dbname=appdb sslmode=prefer"
```

El rol y la base quedan fijados a la credencial y nada del flujo de datos se reescribe. El
proxy no mira el SQL, así que los permisos del propio rol son el límite. Una base en una IP
privada se rechaza salvo que la fijes tú: `-upstream 127.0.0.1:5432` para una base en
Docker del mismo host, o una dirección de la LAN/VPC, con `-upstream-tls disable` (solo
SCRAM-SHA-256) si no tiene TLS. Recetas (también RDS, probado contra uno real) en
[docs/postgres.md](postgres.md); el modelo de seguridad en SECURITY.md §7. MySQL y
MariaDB van igual con `-type mysql`: [docs/mysql.md](mysql.md).

¿Prefieres una base desechable por test o por agente? `kling db up <plantilla>` da una copia
de Postgres lista por microVM con su propia contraseña: [docs/db.md](db.md).

Medido en el lab con un servidor «comprometido» que corre como root dentro:

| Qué intenta | Con MMDS | Con el proxy |
|---|---|---|
| Leer la clave | la lee | solo ve el marcador |
| Usarla contra su dominio | sí | sí, a través del proxy |
| HTTPS directo al dominio, saltándose el proxy | — | bloqueado |
| Que una respuesta le devuelva la clave en eco | sí | no, llega redactada |
| Usar el proxy para otro dominio | — | 403 |

El proxy no añade latencia: 90 ms de mediana por petición frente a 363 ms por HTTPS
directo con un cliente que abre un TLS por petición (el proxy reutiliza el suyo). Lo que
no evita: el invitado puede seguir **usando** la clave contra su dominio; eso lo acota la
clave misma (restringida, de solo lectura, con límites de gasto). Redactar el eco es
defensa en profundidad (un proveedor serio no devuelve la credencial); una respuesta con
una codificación que el proxy no puede inspeccionar (brotli, deflate) se rechaza con 502.

En macOS (backend vz) funciona igual visto desde el invitado: el `kling-vz` de cada
máquina sirve el proxy y el desvío del DNS en su pasarela (172.16.0.1), dentro de su red
de espacio de usuario. Cambia dónde vive la clave: el daemon se la entrega al `kling-vz`
de esa máquina (mismo usuario, por su socket de API 0600), así que queda en el proceso
que también maneja el tráfico de red del invitado, no en un daemon aparte. Qué supone
eso, en SECURITY.md, sección 7.

---

# Operación

## Informe de topología

```sh
kling mcp export -o topologia.html
```

Autocontenido: sin CDN, sin fuentes remotas, sin peticiones al abrirlo — describe la
topología de un homelab y no tiene por qué contárselo a nadie. Se genera en **tu**
máquina, no en el daemon.

Es el mismo árbol de siempre — el host a la izquierda, sus servicios en columna, las
instancias a la derecha — pero navegable: cada caja con hijos se abre y se cierra, y la
que elijas se detalla debajo.

```
                        ┌ eco ──────────┐
                        │ 2 tools       │  no instances · ~250 ms
                        └───────────────┘
                        ┌ engram ───────┐
                        │ 11 tools      │  doesn't run here
 ┌ host ────────────┐   └───────────────┘
 │ ssh://…2.60    − ├───┌ filesystem ───┐   ┌ fs-66e51d ────┐
 └──────────────────┘   │ 14 tools      ├───┤ 244f32b7      │  172.30.0.54 · thawed on demand
                        └───────────────┘   └───────────────┘
```

El borde te dice el estado: verde sirviendo, ámbar dormido, gris punteado listo pero sin
instancia, azul externo. Un servicio punteado no está roto — aparece solo en cuanto
alguien lo llama, y la anotación gris de la derecha dice cuánto costará.

### Cuatro vistas del mismo sistema

| vista | qué enseña |
|---|---|
| **Topología** | el host, sus servicios y las instancias vivas de cada uno |
| **Capas** | lo que atraviesa una llamada: gateway → agregador → microVM → kernel, rootfs, overlay, puente → servidor MCP |
| **MCP** | el catálogo completo: cada servicio con sus herramientas, marcando cuáles escriben |
| **Red** | quién puede salir a internet y quién está aislado, namespace a namespace |

### Profundizar

Pinchar una caja la abre. Si quieres bajar un nivel del todo, el panel ofrece **Drill
down**: ese nodo pasa a ser la raíz y aparece una miga de pan para volver.

```
catalog › filesystem
```

El panel de abajo cambia con lo que selecciones: los datos del nodo, el flujo paso a paso
de una llamada a ese servicio, y — si escribe algo — dónde acaba lo que escribe.

Los nodos se agrupan por la etiqueta `service`, y en su defecto por su snapshot de
origen: dos máquinas del mismo snapshot comparten memoria y van juntas aunque nadie las
etiquetara.

```sh
kling run -from eco -service eco -label tier=prod
```

```
Watch what it writes
Writes via create_directory, edit_file, move_file, write_file.
Lives as long as the instance does → save it to engram.
```

Ese aviso — "ojo con lo que escribe; vive lo que viva la instancia, así que guárdalo en
engram" — es la regla que más confusión causa: el overlay de una microVM muere con ella.
Si una herramienta necesita persistir un fichero, una fila de base de datos o cualquier
otra cosa, el destino correcto es un
[volumen](#volúmenes-lo-que-sobrevive-a-la-microvm) o el servicio de memoria enlazado,
no el overlay del invitado. La vista Capas lo marca en el propio nodo del overlay.

## Memoria: qué es real y qué es caché

Tras muchos ciclos de freeze y thaw, el hipervisor puede enseñar la VM del laboratorio al
80% de memoria. Casi todo es **caché de disco**, no uso real:

```
Cached:      2.9 GiB    ← lo que ves en el panel
AnonPages:   273 MiB    ← memoria de procesos, el número real
```

Se puede comprobar soltándola: la caché cae de 3.098 a 178 MiB, el uso se asienta en
~600 MiB y las microVMs siguen respondiendo. Es memoria reclamable; el kernel la libera
bajo presión.

Dos cosas ayudan:

- **`qemu-guest-agent` en la VM del laboratorio.** Sin él, el hipervisor no distingue uso
  de caché e informa de todo lo que el invitado haya tocado alguna vez. Con él, el panel
  pasó de 3,26 GiB a 961 MiB para el mismo estado real.
- **kindling suelta la caché de página del fichero de memoria tras congelar.** Ese
  fichero se escribe entero y se relee para perforarlo, y luego nadie lo toca hasta que
  alguien descongele esa máquina concreta. Bajó la acumulación de ~150 MiB a ~54 MiB por
  ciclo.

Los snapshots **dorados** no se sueltan a propósito: ahí la caché es precisamente lo que
permite que N instancias compartan páginas.

---

# Referencia

## Convenciones del CLI: salida, JSON, flags

`kling` está escrito para que lo manejen personas y programas (scripts, CI, agentes de
IA) con los mismos comandos. Estas reglas valen para todos los comandos del núcleo y las
comprueba `TestConvencionCLI` (`cmd/kling/convencion_test.go`) contra la versión inglesa
de esta sección ([`guide.md`](guide.md)); las formas de `-json` están fijadas en
[`cmd/kling/testdata/contrato/json.txt`](../cmd/kling/testdata/contrato/json.txt).

**stdout son datos; stderr, todo lo demás.** Una tabla, un id o un documento JSON van a
stdout; el progreso (`checking the guest is serving...`), las notas, los avisos (`! m1:
on hold`, `NOTE: $KLING_HOST ...`), la línea `next:` y los errores van a stderr. `kling
ps -q | xargs kling rm` y `kling ps -json | jq` solo ven filas.

**`-json`.** Todos los listados (`ps`, `image ls`, `template ls`, `volume ls`, `graph
ls`, `sandbox ls`, `context ls`, `plugin ls`, `status`, `version`, `top`, `events`,
`doctor`) y todos los comandos que cambian algo (`run`, `save`, `freeze`, `thaw`,
`pause`, `stop`, `rm`, `start`, `cp`, `machine squeeze|resize|secret|credential`) aceptan
`-json`, una flag booleana sin más. Un comando que actúa sobre varias refs imprime una
línea JSON por ref (JSON Lines). Qué imprime cada uno:

| Comando | JSON |
|---|---|
| `run`, `freeze`, `thaw`, `pause`, `stop`, `start`, `machine resize\|secret\|credential` | la máquina, como la enseña `kling inspect` |
| `rm` | `{"id", "name", "state": "removed"}` |
| `save` | la plantilla (un elemento de `kling template ls -json`) |
| `machine squeeze` | `{"id", "reclaimed_mib", "guest_free_mib", "rss_mib"}` |
| `cp` | `{"machine", "path", "size"}` más `mode` al entrar y `dest` al salir (`-json` pide un fichero, no `-`) |
| `doctor` | `{"ok", "checks": [{"name", "state", "detail", "fix"}]}`, una entrada por comprobación, incluidas las de `kling up -check` |

**Claves.** Un objeto que es una cosa lleva `id` (el id completo; las tablas enseñan 12
caracteres) y/o `name`; su condición es `state` (`running`, `frozen`, `ok`, `warn`,
`fail`, `removed`...), nunca `status` (`plugin ls` aún imprime `status` junto a `state`
para los scripts de 1.x). Los tamaños llevan la unidad en la clave (`mem_mib`, `size`,
`disk_free_bytes`) y las fechas son RFC 3339.

**Errores.** Sin `-json`, un error es `error: <qué>` y, cuando hay un siguiente paso
claro, una segunda línea `try: <comando>`. Con `-json`, es una línea en stderr:

```json
{"error":"cannot talk to the daemon at /run/kling.sock: ...","code":"error","try":"kling doctor"}
```

`error` es para personas y puede cambiar de redacción; `code` es estable: el código de
error del daemon cuando lo mandó (`not_found`, `name_taken`, `disk_full`,
`insufficient_memory`, la lista de `pkg/api/errorcodes.go`) o uno propio del CLI:
`usage`, `daemon_too_old`, `stale_golden`, `agent_capability`, `interrupted`, `error`.
`try` se omite cuando no hay pista. El código de salida es el mismo con o sin `-json`.

**Flags.** Las flags van antes o después de los argumentos (`kling rm m1 -f`), salvo
detrás de `--` o del comando de `exec`, `shell` y `compose exec`. Una flag que no existe,
un valor malo o un argumento que falta es un error de uso: código de salida `2`, `error:`
y `try: kling help <comando>`, nunca la lista cruda del paquete flag. `-h` imprime la
ayuda del comando. Significados comunes: `-json` salida JSON, `-q` solo ids, `-a` incluir
las paradas, `-f` no preguntar (o seguir, en `logs` y `audit`), `-H` el endpoint del
daemon (socket o `ssh://usuario@host`; si no, `$KLING_HOST`, el contexto activo, el
socket local), `-e K=V` entorno, `-w DIR` directorio de trabajo, `-force` saltarse una
comprobación de seguridad.

**Marcas y color.** `✓`, `!` y `✗` pasan a `ok`, `!!` y `xx` con `NO_COLOR` puesto, y
`kling top -watch` solo limpia la pantalla con secuencias de escape en un terminal sin
`NO_COLOR`.

## Códigos de salida

Los códigos de salida de `kling` son parte del contrato de 1.x
([`compatibilidad.md`](compatibilidad.md)): un script distingue los fallos sin leer el
mensaje.

| Código | Qué significa |
|---|---|
| `0` | Bien |
| `1` | Cualquier otro error |
| `2` | Uso: comando, flag o argumentos que no valen (también un nombre de comando retirado en 1.0) |
| `3` | El daemon habla un API más viejo que este `kling`: actualiza el daemon |
| `4` | Dorado obsoleto: la plantilla es de otro VMM o de otra versión; vuelve a congelarla |
| `5` | Al agente de invitado de la imagen le falta una capacidad que pidió el comando |
| `130` | Interrumpido con Ctrl-C o SIGTERM (128 + SIGINT, como una shell) |

`kling exec`, `kling shell` y `kling try` salen con el código del comando que corrió
dentro de la microVM (un `1` de `grep` no es un fallo de kling); solo usan la tabla de
arriba cuando kling falla antes de tener uno. Un comando de una extensión sale con el
código de la extensión.

## Requisitos

- Un host con KVM y `cpu: host` (o equivalente) para que pasen las extensiones de
  virtualización
- Si corre anidado, virtualización anidada activada en el host padre
- `firecracker` + `jailer`, `e2fsprogs`, `squashfs-tools`, `curl`, `jq`
- En **macOS**: Apple Silicon con macOS 14+, nativo con el backend `vz` (`kling-vz`, sin
  root ni VM Linux); o M3+ con macOS 15+ corriendo Firecracker dentro de una VM Linux con
  virtualización anidada — ver [En un Mac](#en-un-mac-apple-silicon)

## Scripts

| | |
|---|---|
| `scripts/install.sh` | Instalador curl-pipe-sh: descarga el binario de la release y verifica SHA256 |
| `scripts/release.sh` | Crea el tag y lo pushea; dispara el workflow de release |
| `scripts/10-provision-lab.sh` | Crea la VM del laboratorio en Proxmox |
| `scripts/20-install-firecracker.sh` | Instala Firecracker y jailer desde la última release |
| `scripts/30-fetch-artifacts.sh` | Descubre y descarga kernel + rootfs desde CI |
| `scripts/40-bench-boot.sh` | Mide arranque en frío, snapshot y restore |
| `scripts/50-prepare-image.sh` | Inyecta `overlay-init` y registra la imagen base |
| `scripts/70-build-minimal-image.sh` | Construye la imagen base `min`, o una base de familia de runtime (`node`, `python`) |
| `scripts/71-build-glibc-base.sh` | Construye la base glibc con `chrome-headless-shell` (35% menos disco, arranque 3,4× más rápido que el Chromium de Alpine) |
| `scripts/81-base-image.sh` | El constructor de imágenes `base`: una capa con paquetes y el agente de invitado genérico (`kling image build -builder base`); también el motor de capas del constructor `llm` |
| `scripts/builders/llm` | El constructor `llm` de `kling ai model add`: llama.cpp + un GGUF fijado sobre una base Debian trixie |
| `scripts/96-von-bench.sh` | Mide un modelo VON: frío y thaw hasta el primer token, tokens/s, memoria de N réplicas, semillas |

## Mapa de la documentación

| Documento | Qué cubre |
|---|---|
| [`docs/README.md`](README.md) | Índice de todo lo que hay bajo `docs/` |
| [`docs/extensions.md`](extensions.md) | Escribe una extensión en 10 minutos: `examples/hello-extension`, el manifiesto campo a campo, `kling plugin install` |
| [`ext/mcp/README.es.md`](../ext/mcp/README.es.md) · [`ext/sandbox/README.md`](../ext/sandbox/README.md) | Las extensiones de MCP y de sandboxes |
| [`docs/kubernetes.md`](kubernetes.md) | `kindling-operator`: sandboxes desde Kubernetes |
| [`docs/api.md`](api.md) | El API HTTP del daemon sobre el que se construyen las extensiones |
| [`docs/exec-sandbox.md`](exec-sandbox.md) | Sandboxes, exec en streaming y copia de ficheros para agentes de código |
| [`docs/von.md`](von.md) | LLM pequeños desde snapshots dorados: uso, diseño, cifras, plan de GPU |
| [`SECURITY.md`](../SECURITY.md) | Modelo de amenaza, barreras, y lo que NO está resuelto |
| [`CHANGELOG.md`](../CHANGELOG.md) | Cambios por versión; notas de release de [v0.2.0](RELEASE-v0.2.0.md) y [v0.3.0](RELEASE-v0.3.0.md) |
| [`docs/mac-arm64.md`](mac-arm64.md) | Apple Silicon: la receta con Lima, límites, y palancas del arranque en frío |
| [`docs/snapshot-imagen.md`](snapshot-imagen.md) | Snapshots por imagen: `kling run -image` restaura en vez de arrancar en frío; qué se guarda, la clave, cuándo no, tope de disco |
| [`docs/three-layers.md`](three-layers.md) | Imágenes por capas: diseño, mediciones, familias de runtime |
| [`docs/auditoria-estabilidad-2026-08.md`](auditoria-estabilidad-2026-08.md) | La auditoría de estabilidad y determinismo: causas raíz, números antes/después |
| [`docs/chispa.md`](chispa.md) · [`docs/CHISPA-EVAL.md`](CHISPA-EVAL.md) | Chispa, el clasificador lineal diminuto: características, formato `.chispa`, cascada; y su evaluación con commits reales |
| [`docs/chispa-serverless.md`](chispa-serverless.md) | Chispa como tarea serverless de kindling: un dorado congelado por tarea, `kling ai chispa deploy`, thaw y rendimiento medidos frente a en proceso |
| [`docs/intent.md`](intent.md) | Tareas de intención del gateway de IA: plantillas → intención Chispa + Chispa-slots → codificador, con puerta; el dominio como esquema JSON o `intent.Domain` en Go |
| [`docs/domotica.md`](domotica.md) · [`docs/DOMOTICA-EVAL.md`](DOMOTICA-EVAL.md) | Las decisiones del ejemplo de domótica (`kindling-domotica`, un programa aparte en `examples/domotica`): plantillas de la demo → intención Chispa + Chispa-slots, datos libres con su licencia, y su evaluación |
| [`docs/demo-domotica.md`](demo-domotica.md) · [`examples/domotica`](../examples/domotica/README.md) | La habitación de demo: capa 4 (LLM con salida JSON) y la página que enseña la decisión y la microVM de cada capa |
| [`docs/ai-gateway.md`](ai-gateway.md) | El gateway de IA: Chispa clasifica, VON genera, la cascada solo con una evaluación que la respalde, escala a cero, API de OpenAI, cifras medidas |
| [`docs/densidad-zram.md`](densidad-zram.md) | zram para densidad: cuándo ayuda, y cómo medirlo |
| [`docs/aislamiento-por-sesion.md`](aislamiento-por-sesion.md) | Una microVM y un disco por sesión MCP: las opciones sopesadas, el diseño y lo que cuesta |
| [`docs/db.md`](db.md) · [`docs/db-ask.md`](db-ask.md) | `kling db`: una Postgres desechable por microVM, roles, ramas, `doctor`, `tenant-check`, `diff`, `clone` enmascarado; preguntas en lenguaje natural, también desde una página web |
| [`docs/mysql.md`](mysql.md) | MySQL y MariaDB: el proxy de credenciales (`-type mysql`) y las copias MariaDB de `kling db` |
| [`docs/authz.md`](authz.md) | Autorización por operación en el socket del daemon: roles admin e inquilino por las credenciales del par, qué puede hacer cada uno |
| [`docs/postgres.md`](postgres.md) | Conectar tu propia Postgres por el proxy de credenciales: Docker, LAN/VPC, Neon, Supabase, RDS |
| [`docs/grafos.md`](grafos.md) · [`docs/grafos-diseno.md`](grafos-diseno.md) | `kling graph`: varias máquinas y las aristas entre ellas, congeladas, guardadas y ramificadas como una |
| [`docs/cow.md`](cow.md) | `daemon.cow`: discos por reflink para `run -from`, los tres modos y medidas |
| [`docs/hallazgos.md`](hallazgos.md) | Notas de campo — cosas que cuestan horas descubrir por tu cuenta |
| [`docs/releases.md`](releases.md) | Una etiqueta, una release: todos los assets, `SHA256SUMS`, cómo publicar |

## Hoja de ruta

> Histórica: las fases que llevaron kindling del laboratorio a la v0.4. Lo que
> cambió después está en [`CHANGELOG.md`](../CHANGELOG.md).

- [x] **Fase 1** — Laboratorio: una microVM que arranca, snapshot/restore medido
- [x] **Fase 1.5** — `kling`: ciclo de vida, estados, eventos, transporte local y SSH
- [x] **Fase 1.6** — Overlays, snapshots dispersos y dorados con memoria compartida
- [x] **Fase 2** — Red TAP con un namespace por microVM
- [x] **Fase 2.5** — Endurecimiento: privilegios soltados, egress filtrado, límites de caudal
- [x] **Fase 2.6** — Imagen mínima, TTL, cgroups de CPU, reconciliación y guardián
- [x] **Fase 3** — Un servidor MCP real dentro, hablando Streamable HTTP nativo, sin puente
- [x] **Fase 4** — Gateway: enrutar llamada → restaurar → proxy → segar al quedar ocioso
- [x] **Fase 5** — Puente stdio→HTTP: también los servidores que solo hablan por tuberías
- [x] **v0.2.0** — Instalable y autenticado: `kling up`, token del gateway, volúmenes, catálogo
- [x] **v0.3.0** — Denso y paralelo: réplicas, capas, secretos MMDS, allowlist, Mac arm64
- [x] **v0.4.0** — Se recupera solo: `heal`, `verify` de verdad, salud del tráfico, auditoría de supuestos

### Lo que sigue sin resolver

La hoja de ruta está completa; el proyecto no. Lo que queda, ordenado por cuánto duele:

- **Un sistema de ficheros escribible compartido entre microVMs.** Un volumen tiene un
  solo escritor por la física de ext4; el estado compartido entre servicios sigue
  pasando por un servicio de memoria enlazado.
- **Las barreras que faltan** están en [SECURITY.md](../SECURITY.md): el jailer se niega a
  arrancar sin él por defecto en Linux, pero `KLING_JAILER=0` lo evita a propósito; cuota
  de disco blanda, sin cifrado en reposo.
- **`playwright` como imagen monolítica de 2,5 GiB** — el navegador merece su propia
  familia de base ([`docs/three-layers.md`](three-layers.md)).

## Notas de campo

Ver [docs/hallazgos.md](hallazgos.md) — cosas que cuestan horas de descubrir por tu
cuenta, como que las URLs de artefactos de todos los tutoriales de internet devuelven 404.
