# Optimización extrema: primera tanda (2026-12-13)

Meta de la tanda: hacer el doble de rápido y con la mitad de espacio los caminos calientes de kindling, en Linux (Firecracker x86) y en Mac (kling-hv). Cada idea va en su rama y se mide antes y después en las mismas condiciones. Si gana y pasa `go test -race ./...`, gofmt y vet, sale como PR con sus cifras.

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

| PR | qué | ganancia medida (A/B alternado) |
|---|---|---|
| #348 | sin fsync de `mem.full` al rehacerlo en el thaw | copia de un dorado: `memory_ms` 24-26 → 11-13; thaw 62-69 → 52-57 ms |
| #349 | `mem.full` hecho en el freeze, en el almacén CoW, y reutilizado en el thaw con una marca de huella | copia de un dorado: thaw 52-57 → 23-27 ms; thaw hasta exec 63-66 → 32-37 ms; freeze +15 ms; disco: 0 B exclusivos |
| #350 | perforar los ceros del volcado en el daemon y no con `fallocate --dig-holes` | paso de perforado 146 → 78 ms por freeze completo, y 146 → 75 ms en el commit de un fork |
| #351 | el VMM muere en paralelo con el perforado, la precarga y el sello | freeze de una copia de un dorado −27 ms (−20 %); freeze completo −15 ms |

Las cuatro juntas frente a `main`, alternadas en kling-pve (3 rondas × 10, medianas en ms):

| máquina | operación | main | con las 4 | |
|---|---|---|---|---|
| copia de un dorado (`run -from`) | thaw | 82,2 / 77,8 / 76,7 | 26,6 / 26,9 / 24,8 | **3,0×** |
| | thaw hasta exec | 91,9 / 87,3 / 86,5 | 35,6 / 35,5 / 33,3 | **2,5×** |
| | freeze | 151 / 164 / 183 | 117 / 118 / 118 | **−29 %** |
| volcado completo | freeze | 1169 / 1176 / 1097 | 1048 / 1082 / 1118 | −6 % (con el disco cargado) |
| | thaw | 26,1 / 27,7 / 26,0 | 26,0 / 27,3 / 26,0 | igual |

#349 y #351 tocan el mismo trozo del freeze y chocan al fusionarse. La resolución es dejar la muerte del VMM en segundo plano (#351) y poner la construcción de `mem.full` justo después (#349). La integración local que se midió arriba está hecha así.

### Lo que no se cuenta como ganancia

- Parte de la bajada del resync con #349 (17 → 6 ms) sale de tener `mem.full` en la caché de página. Es la misma salvedad que la precarga que ya hacía el freeze con los volcados completos. Un thaw horas después, con la caché vaciada, sigue ahorrándose `memory_ms` (~13 ms) pero no esa parte.
- Una copia congelada pequeña deja en caché su `mem.full` entero, no solo el diff, hasta `soltarRedesDormidas`. Es caché recuperable.
- Ninguna PR quita trabajo de seguridad. El jailer, la marca y el sello siguen igual. Los permisos de `mem.full` (0640, grupo del VMM, cuota) también. #350 además abre el volcado sin seguir enlaces, cosa que `fallocate` no hacía.

## Lo que no funcionó o no se hizo

- **Precarga síncrona de `mem.full` en el freeze** (primera versión de #349): +35 ms de freeze. En segundo plano, con el turno de `precargasMax`, se queda en +15 ms y el thaw no lo nota.
- **Mac.** Ninguna de las cuatro cambia nada en kling-hv (A/B alternado: freeze 71 → 71 ms, thaw 28,9 → 29,2 ms). Allí no hay almacén ni perforado, y matar kling-hv ya cuesta 0 ms. El freeze del Mac es el volcado de kling-hv (43 ms) más el `F_FULLFSYNC` del sello (10-13 ms). Este último es una garantía de durabilidad y no se toca.
- **Arranque del CLI en Mac.** `kling version` tarda 6 ms frente a los 2,1 de un hola mundo en Go. crypto/x509 enlaza CoreFoundation/Security (~0,9 ms) y los `init` de paquetes suman ~1 ms. Como mucho se rascaría 1 ms de los 5,8 del `exec` por CLI. Por la API, `exec` ya va en 0,32 ms. No se hizo.
- **Pool de procesos kling-hv precalentados.** Estimado en ~5 ms del thaw, de 28. `sandbox_init` (~9 ms) es seguridad y se queda. Sin hacer.
- **Los bancos seguidos en kling-pve** no valen para freeze, save ni fork: entre una ejecución y la siguiente el disco del host cambia de carga. Hay que medir siempre alternando.

## Lo siguiente

Por ganancia esperada:

1. **Volcado completo en diferencial «contra cero».** El freeze completo es casi todo el volcado de Firecracker (~370 ms de 256 MiB) más el perforado. Con el seguimiento de páginas sucias activo desde el arranque, el primer freeze sería un `SnapshotDiff` sobre un fichero disperso nuevo: ni escritura entera ni perforado. Esperado: 610 → ~150 ms. Antes hay que comprobar que Firecracker marca como sucias las páginas que escribe el propio VMM (carga del kernel, dispositivos), con una prueba de sha256 de la memoria antes y después.
2. **Copias desde snapshot de imagen en diferencial.** Hoy no se congelan en diff porque su base es una caché que se poda. Fijarla mientras haya copias congeladas daría a estas máquinas lo de #348/#349.
3. **Pool de VMM ya enjaulados en Linux.** spawn + socket son ~7-8 ms de los ~19 del despertar.
4. **Arranque en frío hasta exec** (343 ms en Linux, 140 en Mac). Es el arranque del invitado. Faltan su desglose y un init más ligero.
5. **Espacio.** `mem.file` comprimido o deduplicado entre copias donde no haya reflink, tamaño de imágenes y RAM por VM. No se midió en esta tanda.
6. **Importar OCI.** Escritura de ext4 en paralelo.

## Trampas encontradas

- En kling-pve, `/usr/local/lib/kindling/kling-unpack` es un stub de 19 bytes (`exec cat`). Rompe `kling image import` también al daemon de systemd («layer unpacks to …, config says diff_id …»). No se tocó porque es compartido. El daemon privado corre con `KLING_UNPACK=0`.
- El CI de todas las PRs falla en `govulncheck`: GO-2026-7052 en `net/http` de go1.27.4, arreglado en go1.27.5. Hace falta subir la toolchain y no tiene que ver con estas PRs.
- `bench.py` choca con un dorado `b-tpl` que siga vivo con copias: `template rm -f` no lo quita. En el lab se renombró a `b-tplx`.
- Los tests de `internal/machine` en Linux crean almacenes btrfs de 16 GiB «reservados» en `TMPDIR`. Con un disco al 80 % hay que lanzarlos de pocos en pocos y mirar `df`.
