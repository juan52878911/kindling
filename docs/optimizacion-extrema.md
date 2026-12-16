# Optimización extrema (2026-12-13 a 2026-12-16)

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
5. **RAM en marcha.** Hecho en la cuarta tanda.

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

## Cuarta tanda: RAM de las máquinas en marcha (2026-12-14 a 2026-12-16)

Meta: diez veces menos RAM real del host por máquina viva, y como mínimo la mitad. La mitad de memoria propia se cumple en reposo con python, node y postgres, y en las copias de node que trabajan. No se cumple con alpine, que ya era pequeña, ni en las copias de un dorado recién restauradas, que ya comparten casi todo. Las diez veces solo salen en máquinas ociosas mandando el resto a la swap, que es opcional.

### Qué se cuenta

Todo en kling-pve, con el daemon privado, máquinas de 256 MiB y cuatro imágenes: `alpine:3.20`, `python:3.12-alpine`, `node:22-alpine` y `postgres:16-alpine`. «Carga» es una tarea corta dentro del invitado: un `ls`, un python que importa cuatro módulos, un node que carga `http` y `crypto`, y una consulta de `psql`.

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

La diferencia del exec de python está dentro de lo que cambia de una pasada a otra: en la medida anterior, con los mismos cambios, el p50 iba de 6,2 a 6,7 y el p95 de 7,4 a 8,3 entre las cuatro imágenes.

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

**Leer los ejecutables antes de guardar el snapshot de imagen.** El agente lee los ejecutables y bibliotecas del servicio antes de que se guarde el snapshot con el que arranca `run -image`. Así cada máquina los tiene en el fichero que comparten todas, en vez de leer su copia. Es lo que baja node de 63 a 14 MiB, y su primera carga de 175 a 122 ms. Tiene topes de 8 s, 192 MiB y 64 ficheros, y deja libre un tercio de la memoria. Cuesta disco, una vez por imagen: el snapshot de node pasa de 31 a 163 MiB, y el de las otras tres, a 32, 38 y 61.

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

1. **El Mac.** No se midió el resultado: las máquinas de macOS se quedaron fuera por falta de memoria en el equipo. La base de hv, en `phys_footprint`: alpine 15 MiB, python 34, node 121, postgres 213, y copias de 14-15. Con vz, entre 77 y 192 recién creadas y unos 350 al despertar. Soltar la caché en reposo solo se activa allí con `idle_reclaim=on` y en hv, y los bloques pequeños no se usan. Antes de ponerlo en `auto` hay que medir la cuota de informes de kling-hv. La lectura previa de ejecutables sí actúa allí, porque la hace el agente; su coste en disco y su efecto en esa plataforma están sin medir.
2. **zram en pve.** Con `packaging/zram-kindling.service` en el host, `auto` daría también el segundo paso. Es un cambio en un host que comparten el gateway y sus máquinas.
3. **Un cgroup para el servicio dentro del invitado**, para soltar solo la caché leída después de restaurar y dejar la compartida. Quitaría la excepción de las copias. El riesgo está en las imágenes que ya montan sus propios cgroups, como Docker.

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
- El parámetro de arranque `page_reporting.page_reporting_order` no hace nada: el driver del globo lo pisa al registrarse. Hay que escribirlo en `/sys/module` después.
- Las páginas limpias del volcado dejan de serlo con muy poco. Una compactación, un `drop_caches` a destiempo o pausar a medio desinflar suben la memoria propia de todas las copias.
