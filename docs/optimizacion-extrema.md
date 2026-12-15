# Optimización extrema (2026-12-13 y 2026-12-14)

Meta de la primera tanda: hacer el doble de rápido y con la mitad de espacio los caminos calientes de kindling, en Linux (Firecracker x86) y en Mac (kling-hv). Cada idea va en su rama y se mide antes y después en las mismas condiciones. Si gana y pasa `go test -race ./...`, gofmt y vet, sale como PR con sus cifras.

## Dónde y cómo se midió

- **Linux.** kling-pve (CT 109), con un daemon privado en `/srv/kt-opt` (socket `/run/kt-opt/kling.sock`), nunca el de systemd. Almacén CoW btrfs de 2 GiB, `KLING_UNPACK=0` (ver «Trampas»). Imagen `alpine:3.20` importada, 256 MiB, 1 vCPU.
- **Mac.** El M4, con un daemon privado hv en `~/.kbench-opt` y clones APFS de las imágenes de Juan (`alpine-3-20`).
- **Banco.** `bench.py` cronometra desde el cliente: `run` en frío, `run` desde imagen con snapshot, `exec` (CLI y API), freeze, thaw, pause/resume, save, `run -from` y fork, cada uno «hasta exec» cuando aplica. Da p50 y p95.
- **A/B.** `ab.sh` alterna dos binarios sobre la misma máquina, en tres rondas de 10 ciclos freeze → thaw → exec, y saca medianas de cliente y fases del despertar (`thaw -json`). En kling-pve el disco lo comparten las VMs del gateway y su ruido cambia de una hora a otra. Por eso **solo cuentan las cifras alternadas**: dos bancos seguidos no se comparan en lo que escribe a disco.
- **Traza.** `KLING_FREEZE_TRACE=1` (nuevo, va en #349 y #351) deja en el log del daemon lo que tarda cada paso del freeze. De ahí salieron casi todas las ideas de esta tanda.

## Línea base

Mac, hv, alpine, N=15 (`exec` N=200), ms:

| operación | p50 | p95 |
|---|---|---|
| run en frío | 28,7 | 29,8 |
| run en frío hasta exec | 140,3 | 143,0 |
| run desde snapshot de imagen hasta exec | 36,6 | 39,6 |
| exec (CLI) | 5,76 | 7,34 |
| exec (API) | 0,32 | 0,62 |
| freeze | 70,2 | 76,3 |
| thaw | 27,95 | 28,5 |
| thaw hasta exec | 35,4 | 35,9 |
| pause | 16,7 | 18,9 |
| resume hasta exec | 11,8 | 14,8 |
| save | 76,0 | 84,5 |
| run -from hasta exec | 34,0 | 36,5 |
| fork | 146,1 | 151,9 |

Linux, kling-pve, `main` (ba722dfe), N=10, ms. El ruido de disco del lab mueve freeze, save y fork entre ejecuciones (freeze de 630 a 1150 ms en la misma tarde):

| operación | p50 | p95 |
|---|---|---|
| run en frío | 59,0 | 62,1 |
| run en frío hasta exec | 343,0 | 402,1 |
| run desde snapshot de imagen hasta exec | 357,7 | 561,7 |
| exec (CLI) | 8,42 | 9,9 |
| exec (API) | 1,67 | 2,43 |
| freeze (volcado completo) | 766 | 2737 |
| thaw | 31,2 | 49,2 |
| thaw hasta exec | 48,5 | 75,9 |
| pause | 7,8 | 8,2 |
| resume hasta exec | 16,6 | 17,6 |
| save | 852 | 997 |
| run -from | 58,2 | 64,9 |
| run -from hasta exec | 76,2 | 81,2 |
| fork | 1420 | 1965 |

## Lo que entró (PRs)

Cada PR cumple el mismo listón: la seguridad y la fiabilidad que kindling tiene hoy se mantienen o mejoran. Ser más rápida no basta si empeora alguna en lo más mínimo. Por eso cada una lleva una sección «Guarantees». Ahí dice qué invariante podría tocar (jailer, validación de rutas, permisos, durabilidad, recuperación si el daemon muere, el host se reinicia, el disco se llena o el VMM no muere, carreras y fugas) y por qué se mantiene. También lleva tests de sus caminos de error.

| PR | qué | ganancia medida frente a `main` (A/B alternado, 3 × 10) |
|---|---|---|
| #349 | `mem.full` hecho en el freeze, en el almacén CoW, y reutilizado en el thaw si casa su huella | copia de un dorado: thaw 67-69 → 25-28 ms (**2,6×**); thaw hasta exec 76-78 → 34-38 ms; freeze +24 ms |
| #350 | perforar los ceros del volcado en el daemon y no con `fallocate --dig-holes` | paso de perforado 146 → 78 ms por freeze completo, y 146 → 75 ms en el commit de un fork |
| #351 | el VMM muere en paralelo con el perforado, la precarga y la memoria de #349; el sello lo sigue esperando | sola: freeze −5 ms en una copia de un dorado y −20 ms en un volcado completo. Con #349 se lleva sus +24 ms |
| #353 | Go 1.27.5 en CI y releases (GO-2026-7052) | ninguna: sin ella el CI de todas las PRs, y el de `main`, falla en `govulncheck` |

Las tres de código juntas frente a `main`, alternadas en kling-pve (3 rondas × 10, medianas en ms):

| máquina | operación | main | con las 3 | |
|---|---|---|---|---|
| copia de un dorado (`run -from`) | thaw | 56,6 / 64,4 / 67,7 | 25,4 / 26,0 / 27,2 | **2,4×** |
| | thaw hasta exec | 71,7 / 76,1 / 77,8 | 37,9 / 36,5 / 38,0 | **2,0×** |
| | freeze | 131 / 128 / 129 | 119 / 127 / 129 | igual |
| volcado completo | freeze | 625 / 629 / 691 | 542 / 521 / 1044 | −15 % en dos rondas; la tercera es ruido del disco |
| | thaw | 22,4 / 23,4 / 23,6 | 21,3 / 21,0 / 23,1 | igual |

#349 y #351 tocan el mismo trozo del freeze y chocan al fusionarse. La resolución es dejar la muerte del VMM en segundo plano (#351) y poner la construcción de `mem.full` justo después de `borrarMemoriaAlmacen` (#349). La integración que se midió arriba está hecha así.

### Lo que se cambió al revisar las garantías

La primera versión de esta tanda era más rápida y menos segura. Tres cosas no pasaban el listón:

- **#348 (cerrada): quitar el fsync de `mem.full` en el thaw.** Rehacerlo tras un corte es seguro, porque cada thaw lo construye de nuevo. Pero el fsync es lo único que avisa de un error de escritura diferido (EIO). Sin él, si la caché suelta esas páginas, el VMM leería las viejas: memoria del invitado corrupta sin aviso. El fsync se queda. #349 recupera el tiempo de otra forma: construye la memoria, con su fsync, en el freeze.
- **#351 sellaba antes de ver morir al VMM.** Con la espera después del sello, si el daemon moría en medio quedaba un volcado sellado con su VMM vivo y sin apuntar en `vmm-congelado.pid`. Al reiniciar, reconcile lo habría readoptado como running. Ahora la espera va antes de los permisos, la sincronización y el sello, como cuando iba en serie, y un pánico en la goroutine sale por el freeze en vez de tumbar el daemon. Ganaba 27 ms; sola, ahora gana 5. Hay un test que falla con la versión vieja.
- **El CI no estaba en verde,** ni siquiera en `main`: `govulncheck` encontró GO-2026-7052 en go1.27.4. #353 sube a go1.27.5, y cada PR lleva ese mismo commit para que su CI pase antes de fusionar #353.

### Lo que no se cuenta como ganancia

- Parte de la bajada del resync con #349 (11-16 → 5,5 ms) sale de tener `mem.full` en la caché de página. Es la misma salvedad que la precarga que ya hacía el freeze con los volcados completos. Un thaw horas después, con la caché vaciada, sigue ahorrándose `memory_ms` (~27 ms) pero no esa parte.
- Una copia congelada pequeña deja en caché su `mem.full` entero, no solo el diff, hasta `soltarRedesDormidas`. Es caché recuperable.
- Ninguna PR quita trabajo de seguridad. El jailer, la marca y el sello siguen igual. Los permisos de `mem.full` (0640, grupo del VMM, cuota) también. #350 además abre el volcado sin seguir enlaces ni aceptar un segundo enlace duro, cosa que `fallocate` no comprobaba.

## Lo que no funcionó o no se hizo

- **Precarga síncrona de `mem.full` en el freeze** (primera versión de #349): +35 ms de freeze. En segundo plano, con el turno de `precargasMax`, el thaw no lo nota.
- **Quitar fsyncs.** Solo se puede si se demuestra que nada los necesita tras un fallo, y eso incluye detectar errores de escritura, no solo sobrevivir a un corte. El de `mem.full` no pasó esa prueba (#348).
- **Mac.** Ninguna de las cuatro cambia nada en kling-hv (A/B alternado: freeze 71 → 71 ms, thaw 28,9 → 29,2 ms). Allí no hay almacén ni perforado, y matar kling-hv ya cuesta 0 ms. El freeze del Mac es el volcado de kling-hv (43 ms) más el `F_FULLFSYNC` del sello (10-13 ms). Este último es una garantía de durabilidad y no se toca.
- **Arranque del CLI en Mac.** `kling version` tarda 6 ms frente a los 2,1 de un hola mundo en Go. crypto/x509 enlaza CoreFoundation/Security (~0,9 ms) y los `init` de paquetes suman ~1 ms. Como mucho se rascaría 1 ms de los 5,8 del `exec` por CLI. Por la API, `exec` ya va en 0,32 ms. No se hizo.
- **Pool de procesos kling-hv precalentados.** Estimado en ~5 ms del thaw, de 28. `sandbox_init` (~9 ms) es seguridad y se queda. Sin hacer.
- **Los bancos seguidos en kling-pve** no valen para freeze, save ni fork: entre una ejecución y la siguiente el disco del host cambia de carga. Hay que medir siempre alternando.

## Lo siguiente

Por ganancia esperada:

1. **Volcado completo en diferencial «contra cero».** El freeze completo es casi todo el volcado de Firecracker (~370 ms de 256 MiB) más el perforado. Con el seguimiento de páginas sucias activo desde el arranque, el primer freeze sería un `SnapshotDiff` sobre un fichero disperso nuevo: ni escritura entera ni perforado. Esperado: 610 → ~150 ms. Antes hay que comprobar que Firecracker marca como sucias las páginas que escribe el propio VMM (carga del kernel, dispositivos), con una prueba de sha256 de la memoria antes y después.
2. **Copias desde snapshot de imagen en diferencial.** Hoy no se congelan en diff porque su base es una caché que se poda. Fijarla mientras haya copias congeladas daría a estas máquinas lo de #349.
3. **Pool de VMM ya enjaulados en Linux.** spawn + socket son ~7-8 ms de los ~19 del despertar.
4. **Arranque en frío hasta exec** (343 ms en Linux, 140 en Mac). Es el arranque del invitado. Faltan su desglose y un init más ligero.
5. **Espacio.** Ver «Segunda tanda: espacio».
6. **Importar OCI.** Escritura de ext4 en paralelo.

## Segunda tanda: espacio (2026-12-14)

Meta: la mitad de disco y de RAM por máquina en los caminos reales, y diez veces si se podía. Todo se midió en kling-pve con el mismo daemon privado, máquinas de 256 MiB y tres imágenes importadas: `alpine:3.20`, `python:3.12-alpine` y `node:22-alpine`. En el Mac no se midió esta vez.

### Línea base

`main` (ba722dfe), por máquina, en MiB asignados (no aparentes):

| | alpine | python | node |
|---|---|---|---|
| imagen importada | 16,6 | 61,5 | 178 |
| overlay de una máquina recién arrancada | 8,4 | 11,0 | 8,4 |
| PSS del VMM en marcha | 32 | 66 | 101 |
| de eso, caché de página del invitado | 10 | 26 | 62 |
| `mem.file` de la máquina congelada | 42 | 60 | 94 |

Un dorado de python ocupa 60 MiB y cada copia suya 34 MiB de PSS. Un volumen de 1 GiB recién montado, 48,6 MiB.

Sobraban dos cosas. En disco, casi todo el overlay eran tablas de inodos que el kernel del invitado escribe a cero en segundo plano después de montar (`ext4lazyinit`), y cada bloque escrito ocupa sitio en el fichero disperso. En el volcado, la caché de página del invitado: el apretón con el globo no llegaba a ella, como se explica abajo.

### Lo que entró (PRs)

| PR | qué | antes → después |
|---|---|---|
| #355 | overlays, volúmenes y carpetas compartidas se formatean con `mke2fs -E discard`: sobre un fichero disperso el descarte deja ceros, así que mke2fs marca las tablas de inodos como ya puestas a cero y el invitado no tiene nada que escribir | overlay 8,36 → 0,37 MiB (22×); copia `run -from` 8,41 → 0,42; volumen de 1 GiB montado 48,6 → 0,66 (74×); en el Mac, un volumen nuevo 49 → 17 |
| #356 | el freeze le pide al agente (`POST /drop-caches`, que existía y nadie llamaba) que suelte su caché justo antes de inflar el globo | `mem.file` de node 94 → 41 MiB (2,3×), python 60 → 41, alpine 42 → 40; python con `http.server` corriendo 69 → 61 |

Las dos llevan el commit de Go 1.27.5 de #353, que va primero. Son independientes entre sí y de #349-#352.

En #355 el arranque no cambia, `e2fsck -fn` sale limpio y el sistema de ficheros que ve el invitado es el mismo. La plantilla del overlay se rehace una vez si está hecha a la antigua.

En #356 el apretón ya existía, pero su objetivo deja un colchón de 128 MiB (`balloonSqueezeMarginMiB`). En un invitado de 256 MiB eso es más que la memoria libre de verdad, así que el globo se llenaba de páginas libres y la caché iba entera al volcado. Soltada antes, la recoge el globo y el daemon la perfora. Los detalles:

- Solo en freeze. Al guardar un dorado la caché la comparten todas las copias a través del `mem.file`. Soltarla dejaba el dorado en 45 MiB en vez de 60, pero cada copia subía de 34 a 42 MiB de PSS porque volvía a leer los mismos ficheros en su memoria propia. Desde la segunda copia sale peor, y un test fija que el guardado no la suelta.
- Ni en los freeze en diferencial, igual que el apretón: lo que suelte el invitado son páginas sucias que se vuelcan igual.
- Tiene un plazo de 2 s y lee como mucho 4 KiB de respuesta. Si el agente no contesta, es viejo o devuelve basura, el freeze sigue como antes.
- El agente hace `sync()` antes de soltar, así que lo pendiente del overlay llega al disco antes del volcado.

Ninguna de las dos toca el jailer, verity, el aislamiento, el egress ni los aleatorios por clon.

### Lo que no se cuenta como ganancia

- **El primer proceso nuevo tras el thaw es más lento con #356.** Lee de nuevo desde el disco de la imagen lo que antes venía en el volcado. Primer `exec` de node 76 → 152-180 ms, de python 136-158 → 181 ms. El segundo tarda lo mismo que antes. `drop_caches` solo suelta lo que no está mapeado, así que un servicio que ya corría conserva su código: la primera petición a `http.server` tras el thaw pasa de 16 a 19 ms. `KLING_SQUEEZE_BEFORE_DUMP=0` lo apaga junto con el apretón.
- **La meta de RAM se cumplió a medias.** Una máquina congelada con mucha caché (node) baja a menos de la mitad. Las que tienen poca, casi nada: alpine 42 → 40. La RAM de una máquina en marcha (PSS) no cambia en esta tanda. El suelo de unos 40 MiB del volcado es estado real del invitado: con `init_on_free=1` no baja.
- **Disco.** Lo que ocupa una máquina nueva baja más de 20 veces. La imagen y el kernel se comparten entre máquinas y no se tocaron.

### Lo que no funcionó o no se hizo

- **Rootfs por virtio-pmem con DAX.** Quitaría de cada invitado la caché de la imagen: las páginas vendrían de la caché del host, compartida por todas las VMs. En kling-pve Firecracker 1.17 no crea el dispositivo (`KVM_SET_USER_MEMORY_REGION`: EINVAL). Pasa también con `firecracker --no-api` a pelo, en solo lectura o escritura, y con el fichero rellenado a múltiplo de 2 MiB. El i7-8700T tiene 39 bits de dirección física y Firecracker coloca la región de pmem por encima. Hace falta un host con 40 bits o más, y además resolver lo que cambia: se pierde el limitador de E/S del rootfs, el overlay pasa a ser `/dev/vda` (y los volúmenes, que `pkg/guest/volume.go` cuenta desde `vdc`, se mueven), las imágenes con agentes viejos y los caminos de restauración.
- **Soltar la caché al guardar un dorado.** Medido arriba: peor desde la segunda copia.
- **`init_on_free=1` en el invitado.** No baja el suelo del volcado.
- **Esperar tras soltar la caché.** No hace falta: el globo recoge las páginas enseguida.
- **Mac.** En macOS no se aprieta antes de volcar (el framework repuebla las páginas al desinflar), así que #356 no cambia nada allí. De #355 solo aplica a los volúmenes nuevos (49 → 17 MiB): APFS no perfora con el mke2fs de Homebrew y la plantilla del overlay de `kling up` ya venía sin tablas pendientes.

### Lo siguiente (espacio)

1. **El binario de Firecracker en cada jaula.** El jailer copia 3,6 MiB por máquina, diez veces lo que ocupa ahora su overlay. En una raíz ext4 es una copia de verdad. Con la jaula sobre XFS o btrfs, `copy_file_range` la haría reflink.
2. **Snapshots de imagen.** El espejo en `cow/bases` duplica el volcado: se estima de 84 a 42 MiB por snapshot de imagen. Sin medir.
3. **DAX** en un host con 40 bits de dirección física o más.
4. **`mem.file` comprimido.** Medido en la tercera tanda: entra como opción en #357.
5. **RAM en marcha.** Free page reporting o un globo que se infle en reposo. Sin medir.

## Tercera tanda: volcados comprimidos (2026-12-14)

La pregunta era si compensa comprimir los volcados del freeze (`mem.file`, los diferenciales y el espejo de los snapshots de imagen), con qué algoritmo y a qué coste en el thaw. Se midió en kling-pve con el mismo daemon privado y las mismas máquinas de 256 MiB que en la tanda de espacio, sin #356 (con él, el volcado de node ya parte de 41 MiB).

### Algoritmo

Fuera de línea, sobre volcados reales de kling-pve:

| | ratio | comprime | descomprime |
|---|---|---|---|
| lz4 (el códec de #357) | 2,47× | 185-230 MB/s | 1,19 GB/s |
| zstd -1 | 3,15× | ~360 MB/s | ~1,1 GB/s |
| zstd -3 | 3,45× | ~225 MB/s | ~940 MB/s |

zstd comprime un 30-40 % más, pero el módulo no tiene dependencias y `internal/zstd` de la biblioteca estándar solo descomprime. Habría que vendorizar un codificador entero para ganar unos 8 MiB por máquina. LZ4 por bloques cabe en 300 líneas y descomprime igual de rápido en este host. En el Mac, lz4 -1 da 2,45× a 1253 MB/s comprimiendo y 6717 MB/s descomprimiendo.

### Lo que entró (PR)

#357, apagado por defecto. Con `KLING_COMPRESS_FROZEN_AFTER=<duración>` (solo Linux), un paso más del vigilante comprime el `mem.file` de las máquinas congeladas en completo desde hace más de ese tiempo, cuatro por vuelta como mucho. Resultado: `mem.lz4`, bloques de 1 MiB con su CRC32C, sin guardar huecos ni bloques a cero. El thaw lo descomprime en paralelo a un `mem.file` disperso antes de cargar. Medianas de 5 rondas A/B alternadas; «fría» es con `mem.file` y `mem.lz4` fuera de la caché de página, como una máquina que lleva rato dormida:

| | alpine | python | node |
|---|---|---|---|
| volcado en disco, MiB asignados | 42,6 → 18,2 (2,3×) | 59,7 → 26,6 (2,2×) | 94,7 → 44,7 (2,1×) |
| thaw con `mem.file` en caché | 22 ms | 24 ms | 25 ms |
| thaw en fría | 24 ms | 37 ms | 46 ms |
| thaw comprimida (fría) | 56 ms (+32) | 68 ms (+31) | 100 ms (+54) |
| primer exec tras el thaw | igual (9-11 ms) | igual | igual |
| freeze | igual: se comprime después, en segundo plano | | |
| comprimir, una vez por freeze, un núcleo | 214 ms | 310 ms | 540 ms |

La regla: cada máquina comprimida ahorra 24-50 MiB de disco mientras duerme, y cada thaw paga 30-55 ms más. Compensa en hosts donde el disco limita cuántas máquinas congeladas se guardan, con máquinas que duermen horas o días (servidores MCP ociosos, sandboxes guardados, máquinas de desarrollo de noche). No compensa en las que se despiertan cada pocos minutos. El valor tiene que ser mayor que el intervalo habitual entre thaws de una misma máquina; `1h` es un buen comienzo.

En la primera versión el thaw comprimido de node costaba 190 ms y no 100. La mitad estaba en `load_ms`: el fichero descomprimido se renombraba encima del `mem.file` vacío, y en ese caso ext4 (`auto_da_alloc`) escribe los datos nuevos en el siguiente commit del diario. El fsync del directorio al retirar el sello forzaba ese commit justo antes de cargar, 55-70 ms con node. Ahora se borra antes el marcador y se renombra a un nombre libre. También se quitó la precarga en segundo plano de un fichero recién descomprimido, que ya está en la caché; esto no cambió las cifras.

El desglose del despertar apunta la descompresión en `memory_ms` (60-67 ms con node); la carga del VMM queda en 2-3 ms.

Garantías (detalle en la PR):

- Un volcado comprimido roto o a medio escribir no se carga. Antes de escribir nada se valida la estructura entera: cabecera, cada registro con su CRC, orden y límites de los bloques, un pie con la cuenta y la suma de los registros, y el tamaño frente al sello. Después, cada bloque con su CRC32C. Un test cambia 400 bits al azar y los detecta todos. Hoy `mem.file` no lleva ninguna suma, así que en esto la integridad mejora.
- El compresor descomprime cada bloque y lo compara antes de escribirlo.
- Se comprime sin el cerrojo a un temporal con fsync. Con el cerrojo, solo se publica si el sello, el inodo de `mem.file` y el overlay siguen iguales. Un corte en cualquier punto deja el volcado viejo o el nuevo, nunca uno a medias.
- Sello de esquema 2. `mem.file` queda como fichero vacío, así que un kling anterior llega a «hecho por un kling más nuevo» y no lo toca.

### Lo que no se comprime

- **Dorados, snapshots de imagen y su espejo en `cow/bases`.** Todas las copias mapean su `mem.file` y lo comparten por la caché de página: comprimirlo rompería eso.
- **Las copias congeladas en diferencial** (`run -from`, plantillas). Su `mem.file` es un enlace al almacén que comparte extents con el dorado. Comprobado: una copia `-from` congelada más tiempo que el umbral no se toca y despierta en 67 ms, como antes. Su `mem.full` también vive en el almacén btrfs y comparte con el dorado.
- **Los que no son un fichero regular con un solo enlace**, y los que no tienen sello.
- **macOS.** kling-hv lee la cabecera de `mem.file` (`meta.go`, `kling upgrade`).

### Lo que no funcionó o no se hizo

- **Descompresión perezosa por páginas.** Haría falta un manejador de userfaultfd que sirva las páginas a demanda. kindling no lo tiene: carga `mem.file` con `MAP_PRIVATE` precisamente para que las copias compartan la caché de página. Eso sería otro backend de memoria del VMM. Con 1 MiB por bloque y la descompresión en paralelo, el fichero entero cuesta 60 ms para node.
- **zstd.** Ver la tabla de arriba.
- **Comprimir en el freeze.** Pagaría el freeze y también el thaw de las máquinas que se despiertan pronto. Por eso se hace en segundo plano y pasado el umbral.
- **Lo que se pierde.** Una máquina con `mem.file` todavía en caché despierta en 22-25 ms; comprimida, nunca baja de 56-100 ms. Por eso viene apagado.

## Trampas encontradas

- En kling-pve, `/usr/local/lib/kindling/kling-unpack` es un stub de 19 bytes (`exec cat`). Rompe `kling image import` también al daemon de systemd («layer unpacks to …, config says diff_id …»). No se tocó porque es compartido. El daemon privado corre con `KLING_UNPACK=0`.
- `govulncheck` empezó a fallar en todo el repo (también en `main`) por GO-2026-7052 en `net/http` de go1.27.4. Se arregla con go1.27.5 (#353).
- En `main` también falla de vez en cuando `TestVonBenchConGatewayFalso` (`scripts/`), sin relación con esto.
- `bench.py` choca con un dorado `b-tpl` que siga vivo con copias: `template rm -f` no lo quita. En el lab se renombró a `b-tplx`.
- Los tests de `internal/machine` en Linux crean almacenes btrfs de 16 GiB «reservados» en `TMPDIR`. Con un disco al 80 % hay que lanzarlos de pocos en pocos y mirar `df`.
- `TestVonBenchConGatewayFalso` volvió a fallar en el CI de #355. Pasó al relanzarlo.
- Los tests de `internal/machine` en Linux `TestVMMNoEscribeUnVolumenRO`, `TestRunFromConPersisteAntesDelVMM` y `TestVMMVivoDeNoEscaneaProcConElSocketRancio` fallan en el CT de kling-pve también en `main`: dependen del entorno.
- En ext4, renombrar un fichero recién escrito encima de otro lo vuelca en el siguiente commit del diario (`auto_da_alloc`). Un fsync de directorio poco después lo paga entero.
- virtio-pmem pide que el fichero mida un múltiplo de 2 MiB. Un `firecracker --no-api` a pelo necesita `"drives": []` en su configuración aunque no tenga discos.
