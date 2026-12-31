# Optimización extrema (2026-12-13 a 2026-12-17)

Meta de la primera tanda: hacer el doble de rápido y con la mitad de espacio los caminos calientes de kindling, en Linux (Firecracker x86) y en Mac (kling-hv). Cada idea va en su rama y se mide antes y después en las mismas condiciones. Si gana y pasa `go test -race ./...`, gofmt y vet, sale como PR con sus cifras.

## Dónde y cómo se midió

- **Linux.** el laboratorio (un contenedor LXC con KVM), con un daemon privado en `/srv/kt-opt` (socket `/run/kt-opt/kling.sock`), nunca el de systemd. Almacén CoW btrfs de 2 GiB, `KLING_UNPACK=0` (ver «Trampas»). Imagen `alpine:3.20` importada, 256 MiB, 1 vCPU.
- **Mac.** El M4, con un daemon privado hv en `~/.kbench-opt` y clones APFS de las imágenes ya importadas (`alpine-3-20`).
- **Banco.** `bench.py` cronometra desde el cliente: `run` en frío, `run` desde imagen con snapshot, `exec` (CLI y API), freeze, thaw, pause/resume, save, `run -from` y fork, cada uno «hasta exec» cuando aplica. Da p50 y p95.
- **A/B.** `ab.sh` alterna dos binarios sobre la misma máquina, en tres rondas de 10 ciclos freeze → thaw → exec, y saca medianas de cliente y fases del despertar (`thaw -json`). En el laboratorio el disco lo comparten las VMs del gateway y su ruido cambia de una hora a otra. Por eso **solo cuentan las cifras alternadas**: dos bancos seguidos no se comparan en lo que escribe a disco.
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

Linux, laboratorio, `main` (ba722dfe), N=10, ms. El ruido de disco del lab mueve freeze, save y fork entre ejecuciones (freeze de 630 a 1150 ms en la misma tarde):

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

Las tres de código juntas frente a `main`, alternadas en el laboratorio (3 rondas × 10, medianas en ms):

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
- **Los bancos seguidos en el laboratorio** no valen para freeze, save ni fork: entre una ejecución y la siguiente el disco del host cambia de carga. Hay que medir siempre alternando.

## Lo siguiente

Por ganancia esperada:

1. **Volcado completo en diferencial «contra cero».** El freeze completo es casi todo el volcado de Firecracker (~370 ms de 256 MiB) más el perforado. Con el seguimiento de páginas sucias activo desde el arranque, el primer freeze sería un `SnapshotDiff` sobre un fichero disperso nuevo: ni escritura entera ni perforado. Esperado: 610 → ~150 ms. Antes hay que comprobar que Firecracker marca como sucias las páginas que escribe el propio VMM (carga del kernel, dispositivos), con una prueba de sha256 de la memoria antes y después.
2. **Copias desde snapshot de imagen en diferencial.** Hoy no se congelan en diff porque su base es una caché que se poda. Fijarla mientras haya copias congeladas daría a estas máquinas lo de #349.
3. **Pool de VMM ya enjaulados en Linux.** spawn + socket son ~7-8 ms de los ~19 del despertar.
4. **Arranque en frío hasta exec** (343 ms en Linux, 140 en Mac). Es el arranque del invitado. Faltan su desglose y un init más ligero.
5. **Espacio.** Ver «Segunda tanda: espacio».
6. **Importar OCI.** Escritura de ext4 en paralelo.

## Segunda tanda: espacio (2026-12-14)

Meta: la mitad de disco y de RAM por máquina en los caminos reales, y diez veces si se podía. Todo se midió en el laboratorio con el mismo daemon privado, máquinas de 256 MiB y tres imágenes importadas: `alpine:3.20`, `python:3.12-alpine` y `node:22-alpine`. En el Mac no se midió esta vez.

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

- **Rootfs por virtio-pmem con DAX.** Quitaría de cada invitado la caché de la imagen: las páginas vendrían de la caché del host, compartida por todas las VMs. En el laboratorio Firecracker 1.17 no crea el dispositivo (`KVM_SET_USER_MEMORY_REGION`: EINVAL). Pasa también con `firecracker --no-api` a pelo, en solo lectura o escritura, y con el fichero rellenado a múltiplo de 2 MiB. El i7-8700T tiene 39 bits de dirección física y Firecracker coloca la región de pmem por encima. Hace falta un host con 40 bits o más, y además resolver lo que cambia: se pierde el limitador de E/S del rootfs, el overlay pasa a ser `/dev/vda` (y los volúmenes, que `pkg/guest/volume.go` cuenta desde `vdc`, se mueven), las imágenes con agentes viejos y los caminos de restauración.
- **Soltar la caché al guardar un dorado.** Medido arriba: peor desde la segunda copia.
- **`init_on_free=1` en el invitado.** No baja el suelo del volcado.
- **Esperar tras soltar la caché.** No hace falta: el globo recoge las páginas enseguida.
- **Mac.** En macOS no se aprieta antes de volcar (el framework repuebla las páginas al desinflar), así que #356 no cambia nada allí. De #355 solo aplica a los volúmenes nuevos (49 → 17 MiB): APFS no perfora con el mke2fs de Homebrew y la plantilla del overlay de `kling up` ya venía sin tablas pendientes.

### Lo siguiente (espacio)

1. **El binario de Firecracker en cada jaula.** El jailer copia 3,6 MiB por máquina, diez veces lo que ocupa ahora su overlay. En una raíz ext4 es una copia de verdad. Con la jaula sobre XFS o btrfs, `copy_file_range` la haría reflink.
2. **Snapshots de imagen.** El espejo en `cow/bases` duplica el volcado: se estima de 84 a 42 MiB por snapshot de imagen. Sin medir.
3. **DAX** en un host con 40 bits de dirección física o más.
4. **`mem.file` comprimido.** Medido en la tercera tanda: entra como opción en #357.
5. **RAM en marcha.** Hecho en la cuarta tanda.

## Tercera tanda: volcados comprimidos (2026-12-14)

La pregunta era si compensa comprimir los volcados del freeze (`mem.file`, los diferenciales y el espejo de los snapshots de imagen), con qué algoritmo y a qué coste en el thaw. Se midió en el laboratorio con el mismo daemon privado y las mismas máquinas de 256 MiB que en la tanda de espacio, sin #356 (con él, el volcado de node ya parte de 41 MiB).

### Algoritmo

Fuera de línea, sobre volcados reales del laboratorio:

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

La regla: cada máquina comprimida ahorra 24-50 MiB de disco mientras duerme, y cada thaw paga 30-55 ms más. La quinta tanda bajó ese coste a unos 15 ms, con un ratio de 2,3×. Compensa en hosts donde el disco limita cuántas máquinas congeladas se guardan, con máquinas que duermen horas o días (servidores MCP ociosos, sandboxes guardados, máquinas de desarrollo de noche). No compensa en las que se despiertan cada pocos minutos. El valor tiene que ser mayor que el intervalo habitual entre thaws de una misma máquina; `1h` es un buen comienzo.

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

## Cuarta tanda: RAM de las máquinas en marcha (2026-12-14 a 2026-12-16)

Meta: diez veces menos RAM real del host por máquina viva, y como mínimo la mitad. La mitad de memoria propia se cumple en reposo con python, node y postgres, y en las copias de node que trabajan. No se cumple con alpine, que ya era pequeña, ni en las copias de un dorado recién restauradas, que ya comparten casi todo. Las diez veces solo salen en máquinas ociosas mandando el resto a la swap, que es opcional.

### Qué se cuenta

Todo en el laboratorio, con el daemon privado, máquinas de 256 MiB y cuatro imágenes: `alpine:3.20`, `python:3.12-alpine`, `node:22-alpine` y `postgres:16-alpine`. «Carga» es una tarea corta dentro del invitado: un `ls`, un python que importa cuatro módulos, un node que carga `http` y `crypto`, y una consulta de `psql`.

La cifra que manda es la **memoria propia**: páginas anónimas del invitado según `smaps`. Es lo que el host no puede recuperar sin swap. El PSS añade las páginas limpias del volcado, que el kernel suelta cuando le hacen falta y que ya están contadas como disponibles en `MemAvailable`. Van las dos.

Aparte del invitado, cada máquina cuesta 3,2 MiB de PSS en Firecracker (0,7 propios; el resto es su binario) y entre 0,8 y 1,9 MiB de kernel del host en su cgroup. No hay proceso auxiliar por máquina. El daemon lleva 24 MiB de PSS sin máquinas y con 12 copias, con picos de 46 mientras guarda un dorado.

### Línea base y resultado

Una máquina, en MiB de memoria propia (PSS entre paréntesis). La base es `main` (bbb65bcd), con todo lo de las tandas anteriores:

| | alpine | python | node | postgres |
|---|---|---|---|---|
| recién creada, `main` | 4,2 (22,9) | 15,6 (33,1) | 62,9 (80,5) | 115,5 (132,4) |
| recién creada, ahora | 2,8 (21,5) | 3,9 (27,5) | 14,0 (62,2) | 83,4 (122,6) |
| tras la carga, `main` | 4,8 (23,3) | 39,1 (56,3) | 65,9 (83,5) | 115,5 (132,5) |
| tras la carga, ahora | 3,4 (22,1) | 23,6 (46,9) | 13,8 (63,6) | 82,9 (122,0) |
| 10 min en reposo, `main` | 5,1 | 39,1 | 73,5 | 116,2 |
| 10 min en reposo, ahora | 3,3 (22,3) | 18,7 (42,3) | 14,8 (63,3) | 37,4 (68,1) |
| despertada, `main` | 9,9 (24,4) | 9,9 (25,0) | 10,0 (25,7) | 14,8 (37,3) |
| despertada, ahora | 8,6 (25,2) | 8,6 (24,3) | 8,6 (24,9) | 14,1 (35,9) |

Copias de un mismo dorado (`run -from`), MiB por copia. Aquí la memoria propia incluye la del VMM, porque se lee del cgroup:

| | alpine | python | node | postgres |
|---|---|---|---|---|
| PSS con 1 / 5 / 20 copias, `main` | 23,6 / 10,8 / 8,5 | 25,6 / 21,1 / 11,7 | 24,2 / 11,4 / 8,9 | 32,3 / 17,2 / 14,4 |
| PSS con 1 / 5 / 20 copias, ahora | 22,5 / 9,5 / 7,1 | 23,2 / 18,6 / 10,3 | 23,6 / 10,3 / 7,8 | 32,9 / 16,6 / 13,5 |
| propia con 20 copias, `main` → ahora | 4,2 → 2,9 | 4,8 → 3,4 | 4,5 → 3,0 | 9,0 → 8,1 |
| PSS con 20 copias cargadas, `main` → ahora | 9,2 → 7,8 | 23,4 → 15,4 | 22,0 → 12,6 | 20,4 → 17,2 |
| propia con 20 copias cargadas, `main` → ahora | 4,8 → 3,5 | 18,2 → 10,3 | 14,4 → 5,7 | 13,4 → 10,2 |

Los tiempos no empeoran (p50 en ms, `main` → ahora):

| | alpine | python | node | postgres |
|---|---|---|---|---|
| thaw | 22,6 → 22,6 | 23,4 → 24,2 | 23,9 → 25,2 | 25,5 → 25,1 |
| primer exec tras el thaw | 15,4 → 10,9 | 16,8 → 14,8 | 18,1 → 13,3 | 18,5 → 13,0 |
| exec p50 | 6,3 → 6,4 | 6,0 → 7,4 | 6,3 → 6,4 | 6,6 → 5,9 |
| exec p95 | 7,6 → 7,6 | 7,6 → 9,5 | 7,7 → 7,6 | 8,4 → 7,5 |
| `run -from` | 39,9 → 31,7 | 38,2 → 37,4 | 35,7 → 31,2 | 36,8 → 33,0 |
| primera carga de una `run -image` | 8,0 → 9,1 | 713 → 701-715 | 175 → 121-124 | 21,7 → 21,9 |

La diferencia del exec de python era ruido. Repetida en la quinta tanda con 600 muestras alternas por la API, da p50 / p90 / p95 de 1,8 / 2,3 / 2,8 ms antes y 1,8 / 2,6 / 2,9 después.

### Lo que entró

Va en una sola PR, un commit por idea.

**Informe de páginas libres en bloques de 8 KiB.** El globo ya pedía el informe, pero el kernel del invitado solo avisa de bloques libres de 4 MiB, y en un invitado pequeño casi no hay. El host pasa ahora el tamaño por la línea del kernel (`kling.freeorder`) y el agente lo escribe en `page_reporting_order` al arrancar; el parámetro de arranque propio del kernel no sirve, porque el driver lo pisa al registrarse. Cada hueco le cuesta al VMM un mapa de memoria y Linux da 65.530 por proceso, así que el bloque crece con la memoria de la máquina (8 KiB hasta 256 MiB, 32 KiB con 2 GiB) y ni el peor caso pasa de la mitad. Tras soltar la caché, memoria propia que queda según el bloque:

| | 4 KiB | 8 KiB | 16 KiB | 64 KiB |
|---|---|---|---|---|
| postgres | 35,9 | 38,5 | 42,4 | 48,5 |
| python | 5,7 | 6,5 | 7,5 | 12,6 |
| node | 6,7 | 7,2 | 8,1 | 11,6 |
| mapas del VMM (postgres) | 2.896 | 1.532 | 791 | 311 |

**Soltar la caché de una máquina ociosa.** Con dos minutos sin uso (ni peticiones por el daemon ni CPU del VMM), se pide al agente que suelte su caché de página y el informe devuelve esas páginas. No usa swap. No toca las máquinas que conservan más memoria de su dorado que propia: en ellas la caché está compartida, y soltarla hacía que cada copia la leyera otra vez en memoria suya (node, 65 MiB frente a 13-18). Postgres es a quien más le sirve: 83 → 37 MiB.

**Lo demás, a la swap del host.** En la vuelta siguiente se pide al kernel (`memory.reclaim` en el cgroup de la máquina) que saque de RAM lo que quede. Con `daemon.idle_reclaim` en `auto`, que es el valor por defecto, esto solo pasa si la swap es zram. Con `on` usa la swap que haya. Medido con `on` y swap en disco, 75 s en reposo:

| | propia, antes → en reposo | en swap | primer exec al volver | primera carga al volver (normal) |
|---|---|---|---|---|
| node | 12,4 → 0,8 | 12,2 | 35 ms | 160 ms (51) |
| python | 21,5 → 0,9 | 17,7 | 35 ms | 288 ms (103) |
| postgres | 83,8 → 11,6 | 29,6 | 40 ms | 94 ms (15) |
| 20 copias de node cargadas, por copia | 5,6 → 1,2 | — | 39 ms | 155 ms (47) |

Con esas copias el PSS del invitado baja de 13,7 a 3,1 MiB. Frente a la memoria propia de `main` en reposo son 92 veces menos en node, 43 en python y 10 en postgres, aunque no es RAM que desaparezca: está en el disco, y al volver se paga.

**Leer los ejecutables antes de guardar el snapshot de imagen.** El agente lee los ejecutables y bibliotecas del servicio antes de que se guarde el snapshot con el que arranca `run -image`. Así cada máquina los tiene en el fichero que comparten todas, en vez de leer su copia. Es lo que baja node de 63 a 14 MiB, y su primera carga de 175 a 122 ms. Tiene topes de 8 s, 192 MiB y 64 ficheros, y deja libre un tercio de la memoria. Costaba disco, una vez por imagen: el snapshot de node pasaba de 31 a 163 MiB. La quinta tanda quitó ese coste, y desde entonces solo se hace donde la memoria del snapshot se guarda una vez y comprimida.

**Esperar a que el globo se desinfle antes de pausar.** El volcado se tomaba a medio desinflar, y cada copia y cada thaw repetían el final de ese trabajo. Con hasta 300 ms de espera antes de pausar, una copia de alpine ensucia 2.168 KiB al nacer en vez de 3.092, y una de node 2.384 en vez de 3.564. También baja el primer exec.

### Garantías

- **`memory.reclaim` puede no acabar nunca.** El kernel solo se rinde tras varias pasadas sin sacar nada, y un invitado vivo trae de vuelta lo mismo que sale. Con node estuvo más de dos minutos dentro de esa escritura, con el cerrojo de la máquina cogido y un `kling rm` esperando. Cada escritura pide 16 MiB y a los 250 ms se corta con una señal; entre una y otra se suelta el cerrojo y se mira si alguien pide la máquina.
- **Fallos.** Postgres con 50.000 filas, ocioso y fuera de RAM: se comparó el md5 de la tabla tras volver, tras freeze y thaw, en una copia de un dorado guardado en ese estado y tras reiniciar el daemon. Igual en todos.
- **Agente que no contesta o es viejo.** Soltar la caché tiene plazo y la máquina sigue como estaba.
- **Swap.** No se usa con la del host a medias o sin cgroup por máquina. En `auto` nunca llega a un disco memoria del invitado que no llegara antes.
- **Entre máquinas** no se comparte nada nuevo. Solo las páginas del dorado o del snapshot de imagen, que ya se compartían.

### Lo que no se cuenta como ganancia

- **Las copias recién restauradas** bajan entre un 6 % y un 16 % de PSS. Lo que ensucian son unos 2,2 MiB repartidos en cientos de páginas del kernel y del agente, sin un culpable grande.
- **El PSS baja menos que la memoria propia.** Node recién creada pasa de 80 a 62 MiB: sus ejecutables siguen en RAM, pero ahora son páginas limpias del snapshot, que una segunda máquina de la misma imagen no vuelve a pagar.
- **Postgres** tiene un suelo de unos 37 MiB sin swap: 14 de memoria compartida, 9 de sus procesos, 8 de slabs del kernel y lo que se pierde por fragmentación.
- **Congelar ya era una salida.** Un freeze y un thaw dejan cualquiera de estas máquinas en 9-14 MiB propios, y mientras está congelada no ocupa RAM.

### Lo que no funcionó o no se hizo

- **Compactar la memoria del invitado** antes del informe. Junta huecos más grandes, pero mueve páginas limpias compartidas con el dorado y las vuelve propias: postgres 57 MiB en vez de 38, node 22 en vez de 7.
- **Un handler propio de userfaultfd.** `UFFDIO_COPY` deja páginas anónimas en cada máquina, así que se pierde lo que hoy comparten las copias. `UFFDIO_CONTINUE` las compartiría desde un `memfd`, que es memoria que el host no puede soltar, y mete un proceso del que depende cada fallo de página. En el contenedor del laboratorio, `/dev/userfaultfd` además está denegado.
- **`MADV_PAGEOUT`, `MADV_COLD` o DAMON.** Hacen lo mismo que `memory.reclaim` pero por proceso o para todo el host, y piden más permisos.
- **Evitar la doble caché del rootfs.** virtio-pmem no funciona en esta CPU (segunda tanda). vhost-user-blk no la evita: el invitado guarda su copia igual. Leer los ejecutables antes de guardar el snapshot la quita para lo que más pesa.
- **KSM.** Compartir por contenido entre inquilinos permite averiguar qué hay en la memoria de otro midiendo tiempos. No se ha añadido, ni como opción.
- **El daemon.** Sus 24 MiB son fijos, no por máquina. Con 20 copias son poco más de 1 MiB por cada una.

### Lo siguiente (RAM)

1. **El Mac.** No se midió el resultado: las máquinas de macOS se quedaron fuera por falta de memoria en el equipo. La base de hv, en `phys_footprint`: alpine 15 MiB, python 34, node 121, postgres 213, y copias de 14-15. Con vz, entre 77 y 192 recién creadas y unos 350 al despertar. Soltar la caché en reposo solo se activa allí con `idle_reclaim=on` y en hv, y los bloques pequeños no se usan. Antes de ponerlo en `auto` hay que medir la cuota de informes de kling-hv. La lectura previa de ejecutables no se pide allí, porque no hay almacén comprimido donde guardar el snapshot.
2. **zram en pve.** Con `packaging/zram-kindling.service` en el host, `auto` daría también el segundo paso. Es un cambio en un host que comparten el gateway y sus máquinas.
3. **Un cgroup para el servicio dentro del invitado**, para soltar solo la caché leída después de restaurar y dejar la compartida. Quitaría la excepción de las copias. El riesgo está en las imágenes que ya montan sus propios cgroups, como Docker.

## Quinta tanda: velocidad y recursos (2026-12-15 a 2026-12-17)

Después de bajar la RAM, esta tanda perfiló de nuevo los caminos calientes (freeze, thaw, save, `run -image`, exec, reposo) y recuperó lo que las tandas anteriores habían empeorado. La referencia es `ba722dfe`, el `main` de antes de la primera tanda.

### De `ba722dfe` a ahora

Máquinas de 256 MiB en el laboratorio (x86, 4 CPU, Btrfs), base y final alternadas, 24 muestras por celda: p50, y p95 entre paréntesis. «Copia» es una máquina de `run -image`; `-fresh`, una que arrancó su kernel. El host tenía una carga de 2,2 a 3,5; en las filas con asterisco, de 4 a 8.

| ms, p50 (p95) | alpine | node | python |
|---|---|---|---|
| `run -image` | 53,6 → 24,9 (72,3 → 29,6) | 52,7 → 21,7 (74,2 → 36,8) | 52,8 → 19,6 (68,5 → 32,2) |
| primer exec tras `run -image` | 7,2 → 9,0 (9,5 → 15,6) | 10,7 → 11,4 (15,9 → 43,7) | 12,5 → 14,4 (16,2 → 18,8) |
| primer proceso nuevo tras `run -image` | 6,9 → 5,0 (8,0 → 6,6) | 150 → 107 (174 → 129) | 170 → 173 (198 → 221) |
| `run -image`, caché fría \* | 75,1 → 30,2 (84,4 → 38,3) | 71,3 → 39,2 (126 → 61,4) | 83,4 → 33,5 (96,6 → 49,1) |
| y su primer proceso | 10,8 → 14,6 (12,4 → 20,9) | 213 → 167 (252 → 208) | 321 → 290 (396 → 380) |
| `run -fresh` | 38,7 → 23,9 (77,4 → 118) | 41,3 → 25,5 (155 → 35,4) | 39,4 → 24,3 (48,3 → 29,9) |
| primer exec tras `-fresh` | 74,1 → 72,5 (75,6 → 77,3) | 83,4 → 82,4 (107 → 112) | 82,8 → 78,8 (106 → 110) |
| `run -from` | 47,1 → 32,4 (51,6 → 43,3) | 49,5 → 31,8 (57,7 → 42,0) | 45,4 → 34,1 (49,8 → 37,5) |
| exec | 6,3 → 4,4 (7,9 → 5,5) | 6,3 → 4,5 (9,3 → 7,0) | 6,4 → 4,3 (8,0 → 5,0) |
| exec de un proceso nuevo | 6,5 → 4,6 (7,6 → 5,9) | 39,4 → 37,2 (49,6 → 50,0) | 31,7 → 30,3 (44,0 → 40,9) |
| freeze, 1.º, copia | 1008 → 88,8 (2765 → 350) | 918 → 130 (2691 → 318) | 1057 → 112 (2436 → 345) |
| freeze, 2.º, copia | 969 → 88,0 (1133 → 92,6) | 1014 → 110 (2696 → 127) | 1002 → 108 (2758 → 254) |
| freeze, 1.º, `-fresh` | 1127 → 129 (3251 → 340) | 994 → 149 (2813 → 326) | 1162 → 131 (2719 → 366) |
| freeze, 2.º, `-fresh` | 970 → 131 (1132 → 171) | 1019 → 366 (2864 → 414) | 983 → 156 (2904 → 171) |
| thaw, copia | 24,9 → 20,1 (31,3 → 23,9) | 27,2 → 21,4 (30,2 → 27,0) | 24,9 → 23,1 (33,0 → 27,1) |
| y su primer proceso | 9,1 → 8,7 (11,3 → 11,1) | 64,1 → 60,4 (80,9 → 71,1) | 44,4 → 41,5 (53,9 → 57,4) |
| thaw en frío, copia \* | 33,9 → 27,0 (45,0 → 34,7) | 38,2 → 39,1 (46,1 → 49,7) | 37,7 → 34,2 (46,5 → 42,0) |
| y su primer proceso | 12,5 → 10,3 (15,5 → 14,3) | 82,0 → 91,8 (102 → 117) | 77,7 → 70,3 (98,7 → 97,0) |
| thaw, `-fresh` | 21,9 → 18,6 (28,4 → 22,1) | 23,9 → 19,5 (27,7 → 22,5) | 23,4 → 17,8 (25,6 → 21,2) |
| y su primer proceso | 8,7 → 9,8 (9,7 → 11,2) | 63,4 → 98,5 (70,0 → 134) | 44,7 → 52,4 (68,5 → 62,4) |
| thaw en frío, `-fresh` | 24,8 → 19,1 (35,7 → 24,6) | 32,7 → 21,2 (63,2 → 27,3) | 28,0 → 20,8 (33,3 → 23,1) |
| y su primer proceso | 13,4 → 9,6 (18,7 → 10,8) | 68,3 → 96,9 (111 → 121) | 47,2 → 51,0 (65,7 → 63,9) |
| save | 1153 → 185 (1211 → 206) | 1126 → 390 (3111 → 418) | 1123 → 217 (2076 → 255) |
| fork de una caja | 1216 → 151 (2874 → 432) | 882 → 252 (1073 → 261) | 1098 → 183 (1125 → 469) |
| rm | 27,6 → 25,2 (35,2 → 40,5) | 29,1 → 29,4 (56,5 → 78,0) | 28,4 → 26,0 (145 → 34,9) |

| recursos | alpine | node | python |
|---|---|---|---|
| RAM propia, copia (MiB) | 8,6 → 5,0 | 66,8 → 7,3 | 19,7 → 6,0 |
| PSS, copia (MiB) | 17,2 → 14,5 | 75,2 → 37,3 | 28,0 → 18,5 |
| PSS, `-fresh` (MiB) | 35,7 → 33,6 | 101 → 86,2 | 52,2 → 43,2 |
| disco por máquina en marcha (MiB) | 0,3 → 0,3 | 0,3 → 0,3 | 0,3 → 0,3 |
| disco por copia congelada, fuera del almacén (MiB) | 31,2 → 0,0 | 81,8 → 0,0 | 39,5 → 0,0 |
| y dentro del almacén (MiB) | 0,0 → 3,5 | 0,0 → 18,1 | 0,5 → 14,1 |
| disco por `-fresh` congelada (MiB) | 31,0 → 28,0 | 81,8 → 29,0 | 39,7 → 29,7 |
| CPU en reposo del VMM, copia (µs/s) | 90,1 → 92,2 | 92,3 → 95,2 | 89,3 → 85,2 |
| CPU en reposo del VMM, `-fresh` (µs/s) | 80,6 → 82,1 | 83,3 → 88,8 | 89,1 → 84,9 |
| CPU del daemon con 3 máquinas (µs/s) | 2056 → 1875 | 1923 → 2111 | 2157 → 2143 |

Las filas de freeze son de antes de mover la muerte del VMM detrás del sello, que suma unos 5 ms. El primer exec tras `run -image` tarda algo más porque la máquina se entrega antes, con parte de su memoria aún por leer: las dos cosas juntas bajan en todos los casos. El p95 de 43,7 ms en node sale de ahí, con la caché recién vaciada por el propio banco. La CPU en reposo no ha cambiado: las diferencias son ruido.

### Cómo se lee el disco de una máquina

Una copia congelada ya no deja nada fuera del almacén Btrfs: de 31, 82 y 40 MiB (alpine, node y python) pasa a 0. Dentro, el almacén crece 3,5, 18 y 14 MiB por copia. `btrfs filesystem du` da una cifra mayor, hasta 149 MiB con node, porque suma lo que la máquina comparte con el snapshot de imagen y entre sus propios ficheros. Lo que es solo suyo y no comparte con nadie son entre 0,1 y 0,6 MiB.

En un host sin CoW (`KLING_COW=off`) la copia congelada es un volcado completo en ext4: 29, 29 y 30 MiB, frente a 32, 82 y 40 antes. Un segundo freeze ocupa lo mismo.

### Lo que entró

Un commit por idea, en la misma PR que la cuarta tanda.

**Volcar solo lo que cambió.** Las máquinas arrancan con el registro de páginas sucias de KVM, y freeze y save vuelcan solo esas. El volcado completo se arma con el anterior más la diferencia, y el `mem.file` del próximo thaw se actualiza en su sitio, así que sus páginas siguen en la caché. El registro cuesta entre un 1 y un 6 % en la primera carga de node, y casi nada en alpine.

**Fork y save de una copia recién salida de su imagen.** También vuelcan solo lo que cambió, que era el caso que faltaba. Un `sandbox fork` baja de unos 1.100 ms a 150-215.

**El hash, por hojas.** Al guardar una copia se recalculan solo las hojas de 64 KiB que cambiaron (meta de esquema 6). Con alpine, recorrer la memoria y calcular el hash pasa de ~120 a ~25 ms; con node, de 300-390 a 62-120.

**Freeze con los pasos en paralelo.** La sincronización y la preparación del siguiente thaw van a la vez.

**Un VMM encerrado de repuesto.** Al acabar un `run` se deja un Firecracker sin máquina, ya en su jaula y en su red, para el siguiente. Ocupa ~2 MiB y se retira a los dos minutos sin uso. Se lanza cuando llevan 100 ms sin crearse máquinas: lanzarlo antes chocaba con el primer exec de la recién creada y le sumaba de 3 a 6 ms. `KLING_SPARE_VMM=0` lo apaga.

**Sin procesos auxiliares.** La red se monta y desmonta por netlink, y los subvolúmenes de Btrfs se crean por ioctl, en vez de lanzar `ip` y `btrfs`. La fase de disco de un `run` baja de 4,2 a 0,3 ms.

**Entorno y orden dentro del resync.** Una copia recibe su entorno y su orden en la misma petición que la resincroniza.

**Daemon que duerme.** Sin máquinas, el daemon pasa de gastar 1.868 µs de CPU por segundo a 86, y de 73 despertares por segundo a 5.

**Menos memoria por VMM.** Al arrancar, el daemon le quita a Firecracker las páginas de código que solo usó para arrancar: de 2,7 a 0,9 MiB por máquina.

**CLI que arranca antes.** `kling` ya no compila expresiones regulares ni tablas CRC que la orden no usa: 2,2 ms menos en `ls` y 1,9 en `exec`.

**Una sola copia de la memoria de un snapshot de imagen.** Estaba dos veces en disco: el original y su espejo en el almacén. Ahora el original es un enlace al espejo, que Btrfs guarda comprimido. El VMM lo ve por un montaje de solo lectura de ese único fichero, dentro de su propio espacio de montajes.

**Leer por delante en el orden en que se usa.** Un invitado toca siempre las mismas zonas de memoria al despertar (unos 20 MiB, los decide su kernel). Se piden antes de lanzar el VMM, y el resto de un volcado grande cuando la máquina ya contesta, en trozos de 1 MiB con otros dos por delante. Leer entero el volcado de node pasa de 62 a 49 ms.

**El almacén, sin doble caché.** El disco loop de Btrfs usa E/S directa. Antes cada lectura en frío se copiaba dos veces y el host guardaba dos veces lo leído: hasta 589 MiB de caché con node, y ahora 15. El thaw en frío de una copia baja entre 5 y 10 ms, y en caliente no cambia.

**Casi todas las páginas del despertar, sin comprimir.** En la copia única de la memoria de un snapshot de imagen se guardan sin comprimir las zonas que el invitado lee casi enteras al despertar. Cuestan unos 12 MiB por imagen y ahorran de 2 a 4 ms en cada thaw en frío. Con todas las zonas sin comprimir se ganan otros 2 ms, pero el snapshot de node pasa de 63 a 74 MiB, más de lo que ocupaba antes.

**Sellar antes de matar el VMM.** Si el daemon moría entre la muerte del VMM y el sello del volcado, la máquina perdía la RAM. En la base se perdió 1 de 14 al cortar el daemon justo en esa ventana, y con los pasos en paralelo, 8 de 14. Ahora el VMM sigue vivo y en pausa hasta que el sello está en disco: 0 de 34, con cortes entre 30 y 200 ms en el primer y en el segundo freeze. Cuesta unos 5 ms por freeze. De paso, una máquina cuyo sello falla sigue corriendo en vez de quedar fallida, y después de un freeze cortado el siguiente es completo. Antes podía salir un diferencial sin las páginas del volcado perdido.

### Lo que habían empeorado las tandas anteriores

| | antes de esas tandas | empeoró a | ahora |
|---|---|---|---|
| primer proceso tras el thaw, copia de node | 112-114 ms | — | 105 ms |
| primer proceso tras el thaw, copia de python | 80-85 ms | — | 74-76 ms |
| primer proceso tras el thaw, node con `-fresh` | 63 ms | 190-195 ms* | 93-101 ms |
| primer proceso tras el thaw, python con `-fresh` | 46 ms | — | 54 ms |
| thaw en frío de una comprimida, node | 51 ms sin comprimir | +54 ms | 46 ms |
| thaw en frío de una comprimida, python | 45 ms sin comprimir | +31 ms | 39 ms |
| thaw en frío de una comprimida, alpine | 50 ms sin comprimir | +32 ms | 43 ms |
| snapshot de imagen de node en disco | 62 MiB (dos copias) | 221 MiB | 63 MiB |
| snapshot de imagen de python en disco | 62 MiB | 73 MiB | 27 MiB |
| snapshot de imagen de alpine en disco | 62 MiB | — | 25 MiB |
| exec de python, p50 / p95 por la API | 1,8 / 2,8 ms | ruido | 1,8 / 2,9 ms |

\* Medido con otro banco, en el que la base daba 109-118 ms.

- **Comprimidas.** El volcado se descomprime mientras arranca el VMM, y el compresor se salta las coincidencias de menos de 8 bytes, que ahorran poco y cuestan mucho al descomprimir. El ratio de node baja de 2,59× a 2,31× y descomprimir pasa de 25 a 13 ms. Frente al mismo volcado sin comprimir, la diferencia queda en unos 15 ms.
- **Primer proceso tras el thaw.** El agente apunta qué ejecutables había en la caché antes de soltarla y los pide de una vez cuando se vuelven a lanzar.

### Intercambios que quedan

Faltan por decidir. El valor por defecto es el que está puesto ahora.

1. **Node con `-fresh`, primer proceso tras el thaw: 63 → 93-101 ms**, a cambio de 81,5 → 28,7 MiB de disco por máquina congelada y un freeze varias veces más rápido. Python, 46 → 54 ms por 39,6 → 29,6 MiB; su thaw es 7 ms más rápido, así que la suma queda igual. Solo pasa en máquinas arrancadas con `-fresh` y una vez por thaw; las que salen de un snapshot de imagen van mejor que antes. La causa son 12.000 fallos de página más en el host, al repoblar la memoria que el invitado había devuelto. Se probó a conservar en el volcado los ejecutables usados: el exec vuelve a 66-69 ms, pero el volcado vuelve a 79 MiB. Ese mismo volcado en el almacén comprimido ocuparía 37 MiB, a cambio de unos 300 ms más de freeze y de que la memoria de una máquina que no se puede rehacer dependa del almacén.
2. **Primer proceso de node tras un thaw con la caché del host vacía: 82 → 92 ms** (entre 10 y 17 ms más, según el banco). El thaw en sí no cambia (38-40 ms en los dos lados). La diferencia sale de descomprimir la memoria del snapshot de imagen, que ahora se guarda una sola vez. Sin comprimir nada se recupera más de la mitad, pero el snapshot de node ocuparía unos 93 MiB en vez de 63. Con la caché caliente no hay diferencia, y python y alpine van mejor que antes también en frío.
3. **Sin almacén Btrfs o sin jaula (Mac, XFS) no se leen los ejecutables antes del snapshot de imagen**, porque allí costaría 80 MiB más de disco por imagen. El snapshot de node se queda en 31 MiB, y una máquina de node recién creada usa 63 MiB propios en vez de 14.
4. **Comprimir congeladas (#357) sigue apagado.** Ahora cuesta unos 15 ms por thaw en frío y deja node en 12,8 MiB.

### Garantías

- **Un volcado que no se puede armar no se sella.** Si falla el diferencial, se vuelca entero; si falla el armado o el sello, la máquina se reanuda y su siguiente freeze es completo.
- **Matar el daemon en cualquier punto del freeze no pierde la RAM.** Antes del sello, el siguiente daemon reanuda la máquina; después, la deja congelada. El volcado anterior solo se usa si es el mismo fichero que cargó el VMM.
- **Determinismo.** La memoria y el disco de máquinas con un contenido conocido se compararon por sha256 tras freeze, thaw, save y copia. Son iguales, y los aleatorios de las copias siguen siendo distintos entre sí. Los plazos solo pueden costar tiempo: ninguno cambia el contenido.
- **El repuesto** está en la misma jaula que cualquier máquina, sin ningún fichero de nadie. Sirve a una sola máquina. Si el daemon muere, el siguiente lo barre.
- **La E/S directa del almacén** no cambia lo que se sincroniza ni cuándo. Si el disco no la admite, se sigue como antes y queda en el log.
- **La copia única** solo se aplica a snapshots por imagen, que se vuelven a hacer solos si se pierde el almacén. Los dorados del usuario conservan su original.
- **La descompresión** comprueba el CRC de cada bloque antes de escribirlo, y el VMM no carga nada hasta que ha terminado.

### Lo que no funcionó

- **Compresión de Btrfs para los volcados de máquinas congeladas.** Thaw en frío de node: 32 ms sin comprimir en ext4, 43 en Btrfs, 52 con lzo y 59 con zstd.
- **Páginas de 2 MiB y `KVM_PRE_FAULT_MEMORY`.** Las primeras no dieron nada. La segunda necesita un Firecracker modificado.
- **Traer a la caché los huecos del volcado** antes del primer proceso: 10 ms menos en node, pero llena la caché del host con la memoria entera de la máquina.
- **Ventanas de lectura mayores en el invitado** o compartir bloques entre el volcado y la imagen. No bajan el primer proceso: el coste está en poblar la memoria, no en leer del disco (48 MiB en trozos de 1 MiB son 14 ms).
- **Leer el estado del VMM antes que la memoria.** Sin efecto.

### Lo siguiente

Por lo que se espera ganar:

1. **El VMM de repuesto también para el thaw**: unos 7 de sus 16-20 ms. Hoy la jaula y la red llevan el id de la máquina dentro.
2. **Una transacción de netlink para el cortafuegos** en vez de `nft` e `iptables-restore`: unos 6 ms de CPU por ciclo.
3. **systemd relee la tabla de montajes** con cada jaula: unos 10 ms de CPU por ciclo en el host.
4. **El caso de node con `-fresh`**: volcar al almacén comprimido, si se acepta la dependencia, o mapear los bloques de la imagen en la memoria del invitado.
5. **Que Firecracker lea más de un segmento por petición** o que el kernel del invitado pida la lectura en trozos grandes. Hoy son 128 KiB.
6. **Un sello provisional** atado al arranque del host, para que el VMM pueda morir mientras se sincroniza el volcado: unos 5 ms por freeze.
7. **Medir en el Mac**: reposo con hv y vz, bloques pequeños de informe con hv y su cuota, y los volcados de esta tanda, que allí solo se han compilado y probado con tests.

## Sexta tanda: freeze, rm y jaula (2026-12-30)

La base es `bae9432d`, el `main` que dejó la quinta. El objetivo era bajar todo otro 50 %. Se cumple en el segundo freeze de una copia (−49 a −62 %), en `rm` (−74 a −80 %) y en el disco de una node o una python congeladas tras un rato quietas (−75 y −64 %). En `run`, exec, thaw, primer proceso y RAM, no: más abajo está lo que se midió para saber por qué.

### De `bae9432d` a ahora

Máquinas de 256 MiB en el laboratorio (x86, Btrfs), las dos versiones alternadas en cada vuelta, 9 vueltas por celda: p50, y p95 entre paréntesis. En las filas «por pares», 24 o 25 parejas: p50, y mediana de las diferencias con su intervalo del 95 %. Las de `run -from` y las de 33 s de alpine son de antes del último arreglo (calentar también las páginas devueltas), que solo toca lo que se hace en segundo plano tras el freeze.

| ms, p50 (p95) | alpine | node | python |
|---|---|---|---|
| freeze, 2.º, `run -image` | 105 → 40,3 (116 → 47,8) | 126 → 63,5 (146 → 76,6) | 114 → 50,3 (495 → 56,7) |
| freeze, 2.º, `run -from` | 104 → 39,0 (114 → 54,4) | 121 → 62,3 (134 → 69,6) | 115 → 50,1 (135 → 53,5) |
| freeze, 1.º, `run -image` | 325 → 67,9 (433 → 235) | por pares: 205 → 113, −47 [−90, −26] | por pares: 158 → 86,5, −49 [−103, −37] |
| freeze, 1.º, `run -from` | 101 → 56,9 (121 → 61,6) | 131 → 80,0 (144 → 298) | 112 → 73,3 (316 → 254) |
| freeze tras 33 s quieta | 101 → 40,4 | 132 → 74,2 | 115 → 66,7 |
| freeze y thaw seguidos, `run -image` | 123 → 77,1 (137 → 116) | 147 → 109 (164 → 120) | 132 → 91,1 (519 → 103) |
| freeze y thaw seguidos, `run -from` | 124 → 72,2 (131 → 84,8) | 140 → 104 (152 → 108) | 136 → 87,6 (152 → 90,9) |
| thaw | 22,9 → 19,1 (25,1 → 20,2) | 21,1 → 18,2 (25,6 → 22,3) | 21,4 → 17,7 (44,3 → 19,2) |
| primer proceso tras el thaw | 9,6 → 6,9 (10,5 → 9,2) | 50,6 → 48,3 (53,8 → 59,9) | 27,9 → 28,9 (28,8 → 39,8) |
| rm | 24,2 → 5,1 (29,9 → 6,6) | 26,3 → 5,8 (30,4 → 6,7) | 26,3 → 5,1 (30,9 → 7,3) |
| save | 153 → 136 (162 → 169) | 319 → 302 (367 → 335) | 168 → 153 (188 → 160) |
| `run -image` | 16,1 → 15,4 (18,5 → 17,7) | 16,1 → 16,2 (18,2 → 22,8) | 16,0 → 15,4 (17,3 → 17,3) |
| `run -from` | 13,9 → 13,3 (16,6 → 17,3) | 14,1 → 14,2 (20,6 → 15,7) | 13,9 → 15,3 (14,7 → 19,9) |
| primer proceso | 4,9 → 4,9 | 77,6 → 76,6 | 58,2 → 54,5 |
| exec | 4,4 → 4,2 | 5,4 → 4,6 | 4,1 → 4,0 |
| CPU por ciclo | 589 → 564 | 1255 → 1275 | 765 → 757 |
| **MiB** | | | |
| RAM propia en marcha | 3,5 → 3,4 | 19,0 → 19,1 | 10,9 → 11,0 |
| disco, congelada tras 33 s quieta | 3,4 → 2,8 | 18,8 → 4,7 | 10,9 → 3,9 |

| `-fresh`, ms, p50 | alpine | node |
|---|---|---|
| freeze, 1.º, por pares (40 y 24) | 141 → 98,6, −33 [−45, −28] | 288 → 255, −48 [−99, +11] |
| freeze, 2.º, por pares | 142 → 117, −22 [−26, −19] | 301 → 282, −21 [−42, −9] |
| thaw, por pares | 17,3 → 16,8 | 17,2 → 16,7 |
| primer proceso tras el thaw, por pares | 8,9 → 9,2, +0,1 [0,0, +0,4] | 79,2 → 78,3, 0,0 [−2,8, +2,7] |
| rm | 25,5 → 6,4 | 28,2 → 6,5 |
| disco congelada, MiB | 28,1 → 28,1 | 29,7 → 29,6 |

El primer freeze es la medida que más baila: tiene dos modos, a unos 100 y a unos 300 ms, en las dos versiones. Un banco corto puede dar 140 → 245 o 167 → 101 según cuántas veces caiga en cada uno. Por eso va por pares.

La pérdida de 1,4 ms del primer proceso de alpine `-fresh`, apuntada en la primera versión de esta sección, era ruido de 5 muestras. Con 40 parejas son 0,1 ms.

**Lo que empeora:** nada que se sostenga al repetir, ni de una en una ni con 12 a la vez. El `run -from` de python da +1,4 ms en este banco y 0 en el anterior. El primer proceso cambia mucho de un snapshot a otro (alpine tras el thaw, de 7,2 a 11,7 ms según el dorado), así que se comparó con 4 dorados y 6 snapshots de imagen por lado: queda igual.

Al cerrar la tanda se repitió todo con el código final, ya unido a los demás cambios de la 1.0, contra `bae9432d`: 48 parejas por imagen, cambiando de lado a la mitad. p50 en ms, y la mediana de las diferencias con su intervalo:

| `run -image` | alpine | node | python |
|---|---|---|---|
| run | 16,4 → 15,5, −1,3 [−2,1, −0,4] | 16,2 → 16,2, −0,2 [−0,7, +0,7] | 17,4 → 15,9, −0,8 [−1,5, 0,0] |
| primer exec | 8,2 → 7,9, +0,4 [−0,3, +0,7] | 85,0 → 85,6, +0,1 [−3,9, +2,0] | 67,7 → 67,9, +0,5 [−1,3, +2,5] |
| exec siguiente (`true`) | 4,1 → 3,9, −0,2 [−0,3, 0,0] | 4,8 → 4,7, −0,1 [−0,2, +0,2] | 4,3 → 4,1, −0,1 [−0,3, 0,0] |
| freeze, 1.º | 96,2 → 55,9, −40 [−45, −38] | 139 → 102, −39 [−43, −34] | 120 → 78,7, −38 [−44, −32] |
| freeze, 2.º | 101 → 38,8, −62 [−63, −61] | 119 → 57,8, −60 [−65, −59] | 113 → 58,8, −54 [−57, −52] |
| freeze tras 33 s quieta | 90,5 → 51,1, −39 [−41, −36] | 109 → 65,1, −44 [−47, −39] | 99,2 → 59,9, −40 [−43, −37] |
| freeze y thaw seguidos | 121 → 69,1, −52 [−54, −48] | 126 → 75,6, −49 [−55, −45] | 129 → 74,2, −54 [−58, −51] |
| thaw | 21,3 → 18,4, −2,8 [−3,5, −2,0] | 20,0 → 17,4, −1,8 [−2,5, −1,3] | 19,4 → 17,1, −2,4 [−2,9, −1,7] |
| primer proceso tras el thaw | 8,9 → 8,1, −1,1 [−1,5, −0,7] | 49,7 → 49,7, −0,2 [−0,8, +1,1] | 27,9 → 29,1, +1,2 [+0,7, +1,9] |
| rm en marcha | 25,2 → 4,4, −21 [−22, −19] | 27,2 → 7,8, −20 [−22, −19] | 25,5 → 5,7, −20 [−21, −18] |
| CPU de un ciclo | 103 → 73,2, −30 [−31, −29] | 166 → 144, −22 [−24, −20] | 130 → 108, −22 [−22, −20] |
| **MiB** | | | |
| RAM propia en marcha | 3,6 → 3,4 | 5,4 → 5,2 | 4,6 → 4,5 |
| disco, congelada tras 33 s quieta | 3,3 → 2,6 | 12,3 → 4,5 | 8,1 → 3,8 |

La RAM y el disco salen más bajos que en la primera tabla en las dos versiones, porque aquí cada máquina ejecuta un solo programa corto.

El primer proceso depende del snapshot de la imagen, que baila unos 3 ms de uno a otro. El primer exec de node daba +3,0 ms [+1,3, +5,9] con un snapshot por lado y mitad. La cifra de la tabla es de 14 snapshots nuevos por versión, con 6 máquinas cada uno. El +1,2 de python tras el thaw es de la misma clase: con 8 snapshots por versión dio +0,2 [−0,2, +0,5].

El p95 del thaw suelto sale peor en node (45,9 → 60,9) y en python (24,3 → 43,3). Los lentos caen en las mismas vueltas en las dos versiones, recién importadas las imágenes, y lo que se espera es el fsync que retira el sello. Con el disco ocupado a propósito y 100 vueltas por imagen, los p50 y los p95 son iguales: 34,0 → 34,4 (62,9 → 62,5) en node y 33,5 → 33,7 (65,9 → 64,6) en alpine. Es decir, con el disco saturado un thaw suelto no gana nada.

### Lo que entró

- **El VMM vuelca en RAM y el daemon escribe en disco.** Firecracker hace fsync de cada fichero que vuelca, con el invitado en pausa, y el daemon tenía que repetirlo sobre los definitivos. Un diferencial de hasta 48 MiB va ahora a un tmpfs que solo existe en el espacio de montajes del VMM. Si no cabe con holgura en RAM y en su cgroup, va a disco como antes.
- **Los fsync del freeze van a la vez**, y el sello se prepara mientras tanto con un nombre temporal. Recibe el suyo cuando los datos están en disco.
- **Freeze y `rm` contestan con la RAM ya devuelta.** El VMM suelta la memoria en ~1 ms; los ~12 ms siguientes son KVM deshaciendo una VM vacía. Eso termina en segundo plano, con el cerrojo de la máquina puesto. Un `rm` con volúmenes sigue esperando a que muera.
- **El directorio del almacén se monta dentro de la jaula**, en el espacio de montajes del VMM (`open_tree` y `move_mount`, Linux 5.12). Antes pasaba por la tabla del host, y systemd la releía entera. En un kernel más viejo se sigue montando en el host.
- **`/run/kindling` vive en la RAM del invitado.** El agente ensuciaba el disco en cada thaw y el freeze siguiente lo pagaba. Es un enlace a `/dev` y no un montaje, para que un entrypoint que vacíe `/run` no falle.
- **save** calcula los digests mientras el disco escribe, y pide al invitado que escriba lo pendiente antes de la pausa, para que las copias no lo repitan.
- **No se guardan las páginas que el invitado devolvió** si el dorado también está vacío ahí. El globo devuelve al host lo que el invitado libera, y Firecracker lo volcaba como ceros escritos. Si el dorado tiene algo en ese sitio, el cero se guarda. La memoria del siguiente thaw las lleva igualmente en caché: sin eso, el primer proceso perdía 3-4 ms.
- **El thaw no busca montajes de una jaula que no existe.** Medio milisegundo.

- **Contar páginas en caché con `cachestat`** (Linux 6.5). El freeze y el `run` recorrían antes un mapa de `mincore`: 2-5 ms por cada fichero de 256 MiB, y ahora 0,1-1,2. En un kernel más viejo se sigue con `mincore`.
- **Los búferes de 1 MiB de las copias se reutilizan.** Junto con lo anterior, un ciclo de freeze y thaw gasta 12-16 ms menos de CPU.
- **El almacén no se cierra mientras se escribe una memoria.** Cada freeze tenía su candado puesto durante un fsync, y los `run` y los thaw de las demás máquinas esperaban. Las escrituras siguen yendo de una en una, con su sitio apartado para que dos no cuenten con el mismo hueco libre.
- **Los huecos se perforan antes de escribir el diferencial.** Buscar qué perforar en un fichero con páginas aún sin llevar a disco costaba 4-5 ms en una node.
- **Un listado ya no espera a que se escriba `cpu.max`.** Al acabar un arranque, el daemon baja el techo de CPU de la máquina con un candado puesto, y `ps` lo pedía sin soltar el global: un cgroup lento paraba todo el daemon. De paso, `List` copia las máquinas de una vez: con 1000, de 147 a 106 µs y de 1003 a 4 reservas (Mac). Con 12 máquinas en el laboratorio no se nota.
- **Las órdenes cortas de `kling` van con un solo hilo**, y las tablas de sumas se calculan solo si hacen falta. Un exec baja de 4,11 a 3,86 ms, y su CPU de 3,8 a 3,2.

### Con varias máquinas a la vez

12 máquinas con cada orden lanzada a la vez, en un host de 4 núcleos, `bae9432d` contra esta tanda ya unida a los demás cambios de la 1.0. 16 vueltas por imagen: p50 en ms, y entre corchetes el intervalo del 95 % de la diferencia entre parejas.

| 12 a la vez | alpine | node |
|---|---|---|
| run | 172 → 155 [−39, +4] | 214 → 213 [−34, +15] |
| exec tras el run | 20,7 → 20,2 [−3,2, +3,3] | 175 → 174 [−46, +26] |
| freeze, 1.º | 458 → 213 [−273, −236] | 1081 → 618 [−625, −376] |
| thaw | 104 → 69,9 [−41, −25] | 171 → 90,4 [−184, −47] |
| primer proceso tras el thaw | 28,5 → 27,4 [−4,5, +2,1] | 190 → 185 [−22, +0,7] |
| freeze, 2.º | 444 → 145 [−322, −269] | 850 → 323 [−581, −383] |
| thaw, 2.º | 80,7 → 62,3 [−21, −14] | 193 → 75,6 [−222, −30] |
| primer proceso tras el 2.º thaw | 22,7 → 23,3 [−1,2, +1,6] | 182 → 177 [−20, +4,7] |
| rm | 46,6 → 19,4 [−31, −25] | 56,5 → 29,8 [−33, −21] |
| CPU por máquina, dos ciclos | 227 → 184 [−48, −40] | 469 → 427 [−55, −29] |

La versión anterior de esta sección, con 8 vueltas, decía que el primer exec de node tras el `run` empeoraba 38 ms y el primer proceso de alpine 5. No se repite: en 20 vueltas nuevas el exec sale en +1,9 ms [−28, +18], con un segundo de pausa en +0,4 [−11, +6], y en la tabla de arriba, mejor. Era ruido.

**La cola del thaw.** En una de cada cuatro tandas, cada carga pasaba de 4 a unos 90 ms. La memoria ya estaba en caché. Lo que tardaba era el fsync que retira el sello del volcado: con el disco ocupado, el thaw lo esperaba con uno de los dos turnos de arranque cogido y los demás hacían cola detrás. Ahora, si el sello aún no está retirado cuando el VMM está listo, el thaw carga en pausa, suelta el turno y espera al disco después. El invitado sigue sin correr hasta que el sello está retirado en disco. 28 tandas por imagen, con el mismo código salvo eso:

| tanda de 12, ms: p50 (p95) | alpine | node |
|---|---|---|
| thaw | 101 (453) → 103 (167) | 127 (547) → 123 (202) |
| thaw, 2.º | 92,7 (381) → 94,0 (176) | 112 (621) → 132 (179) |
| freeze, 2.º | 173 (253) → 179 (913) | 413 (659) → 424 (640) |

En la mediana, las diferencias entre parejas del thaw incluyen el cero. En la misma pasada, el segundo freeze de la tanda de alpine sale 12 ms peor [+4, +28] y el p95 lo pone un par de tandas lentas. En node no se repite [−59, +53], y el freeze no pasa por el código que cambió.

Una primera versión cedía el turno y lo volvía a pedir para cargar. Se quitó: el sello pasaba retirado todo el tiempo de la cola, y un corte en ese rato perdía la memoria.

Lo que cambia cada mejora, en parejas alternadas y con su intervalo del 95 %:

- **`cachestat` y búferes, 8 a la vez:** en alpine, el `run` más lento de cada tanda baja 12 ms [−19, −5] y el p50 del segundo freeze, 7 [−11, −3]. En node casi todo es ruido.
- **Candado del almacén, 12 a la vez (24 tandas):** el p50 del thaw de node baja 15 ms [−34, −10] y el más lento de cada tanda, 40 [−58, −24]. En alpine, el freeze y la CPU, sin diferencia.
- **Perforar antes, de una en una (32 parejas):** el segundo freeze baja 1,6 ms en alpine [−3,7, −0,6], 3,1 en node [−5,2, −1,2] y 3,0 en python [−4,5, −1,1]. La CPU por ciclo baja 5,4 en node [−7,8, −0,9] y 4,0 en python [−7,3, −1,0]. El `rm` de python sube 0,4 [0,0, +0,8]; en las otras dos no se mueve.

**De dónde salen los p95.** El primer freeze de node tarda a veces 130-370 ms en vez de 100. Con la traza de pasos, lo que crece es la sincronización: 60 ms en vez de 28. Pasa en las primeras máquinas tras un rato largo de escrituras seguidas y se va solo. No sale al reiniciar el daemon ni tras un rato parado. Todo apunta al disco del host, que comparten las dos versiones.

### La salida de los procesos

El agente mandaba un evento por cada lectura, y cada evento pasa por el invitado, el daemon y el cliente. Un programa que escribe en trozos pequeños producía miles. El primer trozo sigue saliendo en el acto. Lo que llega menos de 1 ms después del envío anterior se junta y espera como mucho ese milisegundo. El orden entre stdout y stderr se conserva.

24 parejas con el mismo `kling` y los dos agentes, p50:

| exec | ms | CPU, ms |
|---|---|---|
| alpine, 8 MiB con `head` | 900 → 164 | 1310 → 239 |
| alpine, 8 MiB en trozos de 1 KiB | 116 → 75 | 197 → 147 |
| alpine, 8 MiB en trozos de 64 KiB | 59 → 52 | |
| alpine, 2.000 líneas | 47,8 → 29,0 | 83 → 33 |
| alpine, 20 líneas | 3,4 → 1,9 | 5,7 → 2,7 |
| alpine, una línea | 1,5 → 1,5 | |
| python, 8 MiB con `print` | 172 → 132 [−103, +0,8] | |

Los procesos de fondo guardan su salida en un anillo que tenía un trozo por escritura. Ahora las escrituras pequeñas del mismo flujo comparten trozo, y quien sigue la salida la recibe junta. Guardar 1 MiB escrito byte a byte ocupaba 60 MiB de la memoria del invitado y ahora ocupa 1,2 (medido en un test del paquete). 16 parejas en microVM:

| proceso de fondo, python | ms | CPU, ms |
|---|---|---|
| 300.000 bytes de uno en uno | 1272 → 977 [−426, −212] | 1651 → 1051 [−725, −471] |
| 8 MiB en trozos de 1 KiB | 76,5 → 61,9 [−25, +5,9] | 118 → 90 [−43, +3,2] |
| 20 líneas | 2,8 → 3,1 [−0,7, +0,6] | 5,0 → 3,5 [−2,2, −0,5] |
| una línea | 1,8 → 1,8 | 2,8 → 2,8 |

### Apagado: el freeze en una sola escritura

Se enciende con `KLING_FREEZE_LOG=1` en el entorno del daemon. El estado, el diferencial y el sello van juntos a `volcado.reg`, y el freeze contesta cuando ese fichero está en disco. Después, con el cerrojo de la máquina puesto, el registro se pasa a los ficheros de siempre y se borra.

| ms, p50, apagado → encendido | alpine | node |
|---|---|---|
| freeze repetido | 37,2 → 22,4 | 60,8 → 37,8 |
| freeze y thaw seguidos | 76,7 → 91,7 | 107 → 135 |

- Gana 15-23 ms en el freeze y pierde 15-28 si el thaw llega enseguida, porque espera a que el registro esté en su sitio. El diferencial se escribe dos veces.
- El registro termina en una suma, que se escribe cuando el resto y el overlay ya están en disco. Sin ella no vale. Lleva versión de esquema y la huella del overlay: si el disco siguió, no se aplica.
- Un disco lleno al pasarlo a su sitio ya no hace fallar el freeze: falla el siguiente thaw, que se puede repetir cuando haya hueco.
- Un kling anterior no conoce `volcado.reg`. Si se vuelve a él justo tras un corte, da la máquina por parada: conserva el disco y pierde la memoria.
- 40 muertes del daemon en freezes diferenciales, 7 de ellas después de contestar: ninguna perdió datos. `90-e2e.sh` da 90 de 90 con él encendido.

### Apagado: un VMM de repuesto para el thaw

Se enciende con `KLING_THAW_SPARE=1` en el entorno del daemon. Unos 100 ms después de cada freeze se lanza el Firecracker que usará el siguiente thaw de esa máquina, encerrado y vacío.

| ms, p50 (p95), apagado → encendido | alpine | node | python |
|---|---|---|---|
| thaw | 18,2 (21,2) → 16,2 (19,0) | 19,2 (59,1) → 17,6 (70,8) | 17,2 (26,1) → 15,3 (17,6) |
| diferencia entre parejas, IC 95 % | −2,4 [−3,2, −1,7] | −0,9 [−2,0, +0,4] | −2,2 [−2,7, −1,5] |
| primer proceso tras el thaw | 8,5 (10,3) → 8,3 (10,0) | 49,8 (56,7) → 48,8 (53,0) | 30,8 (34,8) → 30,1 (33,7) |
| freeze repetido | 44,0 (57,2) → 45,2 (60,0) | 64,5 (170,8) → 67,5 (177,1) | 60,2 (67,1) → 58,1 (69,5) |
| freeze y thaw seguidos | 77,9 (89,9) → 76,6 (85,0) | 84,6 (459,0) → 82,7 (206,1) | 75,1 (86,7) → 77,1 (84,1) |
| `rm` de una congelada | 5,3 (6,1) → 7,6 (8,7) | 5,4 (6,4) → 7,6 (8,5) | 5,2 (6,1) → 7,6 (9,2) |
| CPU de un ciclo de freeze y thaw | 89,2 → 91,6 | 166,7 → 164,8 | 123,3 → 125,8 |

64 parejas por imagen. Cada uno de los dos almacenes llevó la opción encendida la mitad de las veces, para que la diferencia entre ellos se cancele.

**La estimación de la primera versión de esta sección no se cumple.** Decía 5,5 ms menos de thaw por 3 MiB y 25 ms de CPU. Son unos 2 ms en alpine y python, y en node el intervalo incluye el cero. El coste también es menor:

- **RAM:** 1,9 MiB de PSS por máquina congelada. De ellos 0,2 son anónimos; casi todo lo demás es el binario, que el kernel puede soltar. Al matar 16 repuestos volvieron 0,3 MiB por cada uno.
- **CPU:** de 5 a 10 ms más por freeze si no llega ningún thaw (dos medidas con 16 máquinas). Si llega, el lanzamiento se ahorra en el thaw y el ciclo sale igual.
- **Disco:** 3,5 MiB por máquina, la copia del binario en su jaula.
- **`rm`:** 2,3 ms más, los de matar el repuesto.

Gana menos de lo previsto porque el thaw espera a otra cosa. Retirar el sello del volcado lleva un fsync de 4-5 ms en este disco, y antes quedaba tapado por el arranque del VMM. Con repuesto, la carga se hace en pausa mientras tanto, y el invitado no corre hasta que el sello está retirado en disco.

- **Apagado no cuesta nada.** Contra el binario anterior, con otras 64 parejas por imagen, todos los intervalos incluyen el cero: thaw +0,1, 0,0 y 0,0 ms; CPU por ciclo +0,5, −1,5 y +1,2 ms. No hay ningún proceso de más.
- **Es un VMM como los demás:** mismo jailer, uid, cgroup con sus límites, red y capacidades. Firecracker pone el filtro seccomp de su hilo principal al cargar la VM. Hasta entonces el repuesto solo tiene el del hilo de la API, como cualquier VMM que arranca, pero espera así minutos en vez de milisegundos. En ese tiempo no hay invitado, y solo el daemon le habla. Tras el thaw tiene los mismos filtros que cualquier máquina.
- **No tiene nada de la máquina hasta el thaw.** En su jaula solo están el binario y los dispositivos. El volcado, los discos y el almacén entran cuando se usa. Sirve a la máquina de su red y a ninguna otra.
- **Si falta, ha muerto o no encaja, el thaw lanza uno nuevo.** Uno colgado se descarta a los 0,2 s.
- **Hay un tope de 16** (`KLING_THAW_SPARE_MAX`). Al llegar a él se retira el más antiguo, si lleva más de un minuto esperando. Las congeladas sin repuesto despiertan como siempre.
- **Un thaw en los primeros 100 ms tras el freeze no lo encuentra** y tarda lo de siempre.
- **75 muertes del daemon** con el repuesto a medio lanzar, en espera o en pleno thaw: la memoria y el disco volvieron iguales por sha256 y no quedó ningún proceso suelto. Al cerrar el daemon se retiran todos.
- `90-e2e.sh` da 90 de 90 con él encendido y apagado. El determinismo, 11 de 11 con él encendido, sin el apartado de SSH.

### Garantías

- **Ningún dato depende de menos fsync.** El que se ahorra es el del tmpfs, que no es un disco. Los definitivos se sincronizan todos antes de que el sello tenga nombre, y si uno falla no hay sello y la máquina se reanuda.
- **Una página devuelta se omite solo si vale cero en los dos lados**: se compara byte a byte en el volcado y el dorado tiene que tener ahí un hueco. Si perforar falla, falla el freeze. Se probó con cinco ciclos que escriben, liberan y vuelven a pedir memoria, con sha256 de todo.
- **Matar el daemon no pierde nada.** 50 muertes con SIGKILL en puntos al azar del freeze (30 con almacén, 10 sin él, 10 sin él y sin jaula): la máquina volvió siempre con su memoria y su disco iguales por sha256. Otras 56, con una máquina nueva cada vez para que todos los freezes fueran diferenciales, dieron lo mismo; 8 llegaron después de que el freeze contestara. En 25 muertes a mitad de `rm`, bastó con repetirlo si la máquina seguía en la lista, y no quedaron procesos ni ficheros.
- **La jaula enseña lo mismo que antes** y no hay nada nuevo en la tabla del host. El daemon lee el volcado por el descriptor del montaje, con las mismas comprobaciones de dueño y tipo que a cualquier fichero que sale de una jaula.
- **Determinismo:** `91-e2e-determinismo.sh` da 14 de 14, con las imágenes servidas desde ficheros locales. En la última pasada se dejó fuera el apartado de las claves SSH, que instala `openssh` de internet: los otros 11 pasan. `90-e2e.sh` da 90 de 90 sin internet. `e2e-diff-freeze.sh` no se corrió: necesita descargar Postgres.

### Lo que se corrigió al revisar

Una revisión independiente del diff encontró seis fallos. Cada arreglo lleva un test que falla sin él:

- **Un registro de freeze ilegible se borraba** como si no hubiera nada que aplicar. Ahora se conserva y el error se dice.
- **La marca de freeze en curso llega al disco antes de la pausa.** Con el disco lleno, el freeze falla sin haber tocado al invitado. No cuesta nada medible.
- **Los volcados en RAM tienen un tope entre todos.** Cada uno miraba la RAM libre por su cuenta, y varios a la vez podían contar con la misma. El VMM de repuesto también cuenta la suya.
- **El tmpfs de un volcado a medias se retira al readoptar la máquina**, si el daemon murió en ese momento.
- **Si no se puede montar dentro de la jaula, se monta en el host como antes**, en vez de fallar.
- **`/run/kindling` pasa a ser un enlace**, para no romper los entrypoints que vacían `/run`.

Una segunda revisión encontró cuatro más. Los cuatro se confirmaron y están corregidos:

- **La generación se escribía a través de `/run/kindling`.** Si la imagen deja `/run` escribible, un usuario sin privilegios podía cambiar ese enlace y hacer que root truncara otro fichero del invitado. Ahora se escribe siempre en `/dev/.kindling`, un directorio de root en RAM, y `/run/kindling` es solo un alias. El directorio se comprueba sin seguir enlaces y el temporal se crea con `O_EXCL`.
- **Un sello que no se podía comprobar se tomaba por incompleto.** Al reiniciar el daemon, un error de lectura llevaba a reanudar al invitado con el sello todavía puesto. Ahora solo un volcado incompleto permite reanudar, y el sello se retira antes.
- **El almacén apartaba sitio para un diferencial que se clona dentro de él**, y podía negar un hueco que sí había.
- **Faltaban los tests de regresión del listado de snapshots.** Se habían borrado por error en esta misma rama. Han vuelto todos.

La tercera encontró cuatro más. Los dos primeros ya estaban en `main`:

- **Un sello de las versiones 0.8 a 0.20 se borraba** en vez de devolverse si el VMM no llegaba a cargar, porque no lleva número de esquema.
- **Si el sello se retiraba y su fsync fallaba, no se devolvía.**
- **Sin descriptores libres, una máquina en pausa sin sello contaba como sellada** y perdía su RAM al reiniciar el daemon.
- **Un temporal a medias de un agente anterior dejaba `/run/kindling` sin el fichero de la generación.**

De paso, si quien pidió el thaw se va cuando el invitado ya puede correr, el thaw termina. Antes se cortaba la carga y la memoria del freeze se perdía. Si se va antes, el sello vuelve.

La cuarta miró cómo se devuelve el sello:

- **Una marca devolvía el sello a un invitado que sí había corrido.** Esta rama tuvo unas horas una marca en `/run` que decía «el invitado no llegó a correr», para no perder la memoria si el daemon y el VMM morían con el sello retirado. Se quitó: el kling anterior no la conoce, reanuda al invitado y la deja puesta. Si después muere con el VMM antes de guardar el estado, no queda nada que diga que corrió. Con microVM, bajando de versión tras el corte, 7 de 96 máquinas despertaron con memoria vieja sobre un disco que había avanzado.
- **Un corte entre publicar el sello y borrar la marca del volcado anterior** hacía que el siguiente thaw cortado pusiera el sello viejo sobre el bueno, y se perdía el freeze. Ya pasaba en `main`.
- **Si falla la reanudación de una máquina cargada en pausa, el sello ya no vuelve.** Con varias vCPU, alguna pudo haber arrancado.
- **Si no se puede leer si hay un volcado en curso**, uno sin sello ya no se toma por anterior a los sellos.

Queda la ventana que ya tenía `main`: si el daemon muere con el sello retirado y no hay VMM vivo que reanudar, la memoria del freeze se pierde y la máquina arranca de su disco. Si el VMM sigue vivo, el daemon siguiente lo reanuda.

La quinta encontró dos fallos en cómo sigue el daemon siguiente:

- **Un VMM que seguía cargando cuando volvió el daemon se quedaba en pausa para siempre.** Al arrancar, el daemon espera 3 s a que cada VMM diga su estado, y al que no contesta lo daba por despierto. En `main` acaba siéndolo, porque la carga reanuda sola. Al cargar en pausa, nadie mandaba el Resume. Ahora la máquina queda pendiente, el planificador no le enruta nada y el vigilante la reanuda en cuanto el VMM contesta. Mientras tanto no se puede pausar ni guardar. Si el VMM contesta que no llegó a cargar, la máquina queda fallida y el sello no se devuelve.
- **El sello retirado podía estar solo en memoria.** Si el daemon moría entre el rename y su fsync, el siguiente reanudaba sin sincronizar, y un corte del host podía devolver el sello de un invitado que ya había corrido. Ahora sincroniza siempre antes de reanudar.

Un test de tabla recorre los instantes del thaw con el VMM vivo, muerto o sin contestar y con cada operación de las marcas fallando (EIO, ENOSPC, EMFILE): un invitado que corrió nunca queda con un volcado que valga, y ninguno se reanuda con el sello retirado solo en memoria. En el laboratorio, 50 cortes con 8 thaws en marcha y el disco ocupado, matando el daemon, el VMM, los dos, los dos en dos reinicios seguidos, o pasando por un kling anterior. De las 400 máquinas, ninguna despertó con memoria que no fuera la de su disco. Para el caso del VMM que no contesta se mató el daemon durante la carga y se paró a los VMM hasta después del arranque: antes del arreglo quedaron colgadas 8 de 64 máquinas, y después, ninguna de 64. Con otros 28 cortes de todos los tipos (224 máquinas) tampoco hubo ninguna colgada ni con memoria vieja.

### Lo que no funcionó o no se hizo

- **Soltar del todo el candado del almacén.** Con las escrituras a la vez, sus fsync se estorban: el segundo freeze de node, con 4 máquinas, sube 25 ms [+20, +39]. Por eso van por turnos.
- **Mandar el diferencial al disco mientras se copia**, cada 4 MiB. El primer freeze baja 1-3 ms, pero en ninguna de las tres imágenes el intervalo excluye el cero (python: −2,6 [−4,9, 0,0]).
- **El fsync de la memoria del siguiente thaw.** Son unos 7 ms de CPU por freeze. Se queda: es lo que detecta un error de escritura.
- **Ajustar el recolector de Go.** En el CLI no gana nada, y en el daemon cambiaría CPU por RAM.
- **`encoding/gob` en el arranque del CLI** (0,2 ms). Lo necesita el estado guardado de las carpetas compartidas, y quitarlo impediría leer máquinas ya congeladas.
- **Aflojar el candado de `touchTTL`**, que cada exec toma para reiniciar el plazo de la máquina. Encabeza la espera por candados del código propio, pero son 4,7 µs de un exec de 5,6 ms (12 máquinas, 2.000 execs por segundo y un listado cada 2 ms). No compensa tocar un plazo que decide cuándo se borra una máquina.
- **Más CPU del daemon.** Un `run` y su `rm` le cuestan 17 ms, muy repartidos: ninguna pieza pasa de 3 ms.
- **Páginas de 2 MiB en el dorado.** El primer proceso de node tarda lo mismo (76-78 ms) con ellas y sin ellas, con y sin seguimiento de páginas sucias.
- **Exec por debajo de 4 ms.** De 4,06 ms, 2,0 se van en llegar al `main` de `kling`, 0,35 en preparar, 1,35 en la petición y 0,3 en salir. Un binario mínimo de Go con cliente HTTP ya cuesta 1,8. De lo que inicializa `kling`, unos 0,7 ms solo se quitan separando el cliente y el daemon en dos binarios.
- **El primer proceso de node (~50-75 ms).** Son ~4.300 fallos en el host y ~10.000 de lectura en las tablas de la VM, sobre páginas que ya están en caché. Haría falta `KVM_PRE_FAULT_MEMORY` dentro del VMM, y Firecracker no la usa. `process_madvise` no admite `POPULATE` desde fuera.
- **Traer de una vez las páginas del primer proceso.** Un programa dentro del invitado toca justo después del thaw las páginas de fichero que ese proceso va a usar (9.253 en node, 1.265 en python), y luego se lanza el proceso. Son fallos de página de la VM sobre memoria que el host ya tiene, y cuestan lo mismo en tanda que sueltos. p50 de 16 ciclos:

  | ms | node | python |
  |---|---|---|
  | primer proceso | 52,4 | 35,0 |
  | el mismo con las páginas ya tocadas | 34,2 | 24,6 |
  | tocarlas | 21,9 | 8,8 |
  | el segundo proceso, el suelo | 31,1 | 19,4 |

  En node se pierden 4 ms y en python se ganan menos de 2, sin contar el coste de lanzar ese programa. Hacerlo en segundo plano ayudaría a quien tarde en llegar, a cambio de 9-22 ms de CPU en cada thaw, y habría que adivinar qué proceso viene. Tocar todo lo que el invitado tiene en caché es peor: 45 ms en node.
- **Calentar el exec del invitado durante el resync**, lanzando `/bin/true` de la imagen. Le quita 1,2 ms al primer proceso de alpine y nada claro al de python. No entra: el agente ejecutaría un binario de la imagen sin que nadie lo pida.
- **El resto del thaw.** De ~14 ms en el daemon, 3,0 son el jailer, 1,3 esperar su socket, 2,1 cargar y 4,4 el resync, casi todo fallos de página del invitado (el agente solo gasta 0,3). Mover el ajuste del globo a otro momento no gana nada: ese tiempo reaparece en el resync.
- **La copia del binario de Firecracker en cada jaula** (3,6 MiB). Cuesta ~0,4 ms y un tmpfs no la mejora. Compartirlo daría a todas las jaulas el mismo fichero.
- **El `run`.** El daemon tarda entre 9,7 y 11,2 ms: 4,7-6,2 de resync, 2,5 de carga, 1,0 del VMM y 0,8 de comprobaciones. El CLI pone otros 4,5. El resync son fallos de página del invitado. Tener el VMM cargado de antemano ya existe: es la reserva de sandboxes.
- **La RAM propia de node** (19 MiB). Lo que quedaba por devolver al host se sacó en las tandas de antes. Esta no encontró nada más.
- **Retirar el sello antes de pedir turno**, para que el fsync no cuente dentro. Si el daemon muriera mientras la máquina hace cola, un invitado que no llegó a correr perdería su memoria.
- **La transacción de netlink.** Son ~6 ms de CPU por ciclo, ya en segundo plano. No compensa reescribir el cortafuegos por eso.
- **Fundir los huecos pequeños del diferencial.** De 265 trozos a 67, pero con el doble de datos en disco.
- **Quitar del diferencial lo que quedó igual que en el dorado.** Son ~0,5 MiB en node, y hay que leer el dorado en todos esos sitios.

### Lo siguiente

1. **Encender o no el VMM de repuesto del thaw.** Son unos 2 ms por ~2 MiB de cada congelada. Compensa donde haya pocas máquinas que se despiertan a menudo.
2. **Encender o no el freeze en una escritura.** Compensa si casi nunca se despierta una máquina justo después de congelarla.
3. **Separar cliente y daemon en dos binarios**, por los 0,7 ms de cada orden.
4. **Los freezes grandes y los de `-fresh`** (100-300 ms). Vuelcan decenas de MiB y manda el disco.
5. **Medir en el Mac.** Aquí solo se compiló y se pasaron los tests.
6. **Dos daemons en el mismo host.** Al borrar una máquina, el daemon limpia un segundo después las conexiones que el host recuerda de su IP. Si el otro daemon ya reutilizó esa IP, corta una suya, y un exec puede quedarse colgado hasta 26 s. Con un solo daemon no pasa, porque espera a esa limpieza. Ya ocurría en `main`.

## Trampas encontradas

- En el laboratorio, `/usr/local/lib/kindling/kling-unpack` es un stub de 19 bytes (`exec cat`). Rompe `kling image import` también al daemon de systemd («layer unpacks to …, config says diff_id …»). No se tocó porque es compartido. El daemon privado corre con `KLING_UNPACK=0`. También hace fallar 11 tests de `internal/oci`, que pasan con esa misma variable.
- `govulncheck` empezó a fallar en todo el repo (también en `main`) por GO-2026-7052 en `net/http` de go1.27.4. Se arregla con go1.27.5 (#353).
- En `main` también falla de vez en cuando `TestVonBenchConGatewayFalso` (`scripts/`), sin relación con esto.
- `bench.py` choca con un dorado `b-tpl` que siga vivo con copias: `template rm -f` no lo quita. En el lab se renombró a `b-tplx`.
- Los tests de `internal/machine` en Linux crean almacenes btrfs de 16 GiB «reservados» en `TMPDIR`. Con un disco al 80 % hay que lanzarlos de pocos en pocos y mirar `df`.
- `TestVonBenchConGatewayFalso` volvió a fallar en el CI de #355. Pasó al relanzarlo.
- Los tests de `internal/machine` en Linux `TestVMMNoEscribeUnVolumenRO`, `TestRunFromConPersisteAntesDelVMM` y `TestVMMVivoDeNoEscaneaProcConElSocketRancio` fallan en el CT del laboratorio también en `main`: dependen del entorno. Pasan, como root y como usuario, en un espacio de red propio (`unshare -n`, con sysfs montado y `lo` levantada), con un `TMPDIR` corto y lanzados desde el árbol del repo.
- En ext4, renombrar un fichero recién escrito encima de otro lo vuelca en el siguiente commit del diario (`auto_da_alloc`). Un fsync de directorio poco después lo paga entero.
- virtio-pmem pide que el fichero mida un múltiplo de 2 MiB. Un `firecracker --no-api` a pelo necesita `"drives": []` en su configuración aunque no tenga discos.
- El parámetro de arranque `page_reporting.page_reporting_order` no hace nada: el driver del globo lo pisa al registrarse. Hay que escribirlo en `/sys/module` después.
- Las páginas limpias del volcado dejan de serlo con muy poco. Una compactación, un `drop_caches` a destiempo o pausar a medio desinflar suben la memoria propia de todas las copias.
- Al comparar dos daemons, hay que importar las imágenes con cada versión: llevan su agente dentro. Con el mismo binario en los dos, una imagen vieja seguía dando otras cifras.
- Matar el daemon a mitad de un freeze le quita a la máquina su base diferencial, y los siguientes son enteros. Un banco de cortes que reutiliza la máquina solo prueba el diferencial en la primera vuelta: hace falta una nueva cada vez.
- Sin jaula, el VMM vive en el cgroup de la unidad de systemd del daemon. Si se mata el daemon, el nombre de la unidad no queda libre hasta que muera el VMM.
- Un banco con dos daemons a la vez necesita más de un segundo entre un `rm` y el siguiente `run`. Sin él aparecen cuelgues que no son de ninguna de las dos versiones.
