# Documentación de kindling

Punto de entrada: el [README](../README.md) ([English](../README.md) ·
[Español](../README.es.md)), que es una introducción corta; la web publicada está en
[kindling.asccilabs.com](https://kindling.asccilabs.com). Lo que hay aquí es lo que no
cabe en él: la guía completa, recetas reproducibles, auditorías con números, y las notas
de campo que evitan repetir horas de depuración.

## Guías

| Documento | Qué cubre | Léelo si… |
|---|---|---|
| [`guia.md`](guia.md) · [`guide.md`](guide.md) | La guía completa (el README largo de antes): arquitectura, el CLI entero, almacenamiento, extensiones, rendimiento, seguridad y operación, con las cifras medidas | quieres el recorrido completo antes de entrar en un tema |
| [`mac.md`](mac.md) | kindling nativo en macOS con el backend `vz`: requisitos, instalación, imágenes copiadas desde Linux, launchd y límites | vas a correrlo en un Mac sin VM Linux |
| [`mac-arm64.md`](mac-arm64.md) | kindling en Apple Silicon: la VM Lima con virtualización anidada, los límites honestos (M3+, ~16 s de arranque en frío) y las tres palancas medidas para bajarlo a ~2,5 s (`-bundle`, `-cpu-pct 100`, http-proxy) | vas a correrlo en un Mac |
| [`releases.md`](releases.md) | Una etiqueta, una release: todos los assets (núcleo y extensiones), el `SHA256SUMS` único, los módulos del repo y cómo crear una release | mantienes el proyecto o quieres compilar desde fuentes |
| [`compatibilidad.md`](compatibilidad.md) | Qué promete kindling 1.x: qué es estable, experimental o interno, qué es MAJOR/MINOR/PATCH, la deprecación, qué versiones se mezclan, la matriz de compatibilidad y lo que falta antes de 1.0 | quieres saber qué puedes dar por fijo, o vas a cambiar algo público |
| [`actualizar.md`](actualizar.md) | Cómo se actualiza: qué persiste kindling y qué rompe un cambio de versión, el `schema` de cada fichero y `kling upgrade` paso a paso | vas a actualizar un host o a cambiar un formato en disco |
| [`firmas.md`](firmas.md) | La firma de cada release (`SHA256SUMS.minisig`, minisign/ed25519) y su atestación de procedencia: qué exige kling y desde cuándo, cómo generar, guardar y rotar la clave, y cómo verificar una release a mano | mantienes el proyecto o quieres comprobar de dónde salió un binario |
| [`kubernetes.md`](kubernetes.md) | `kindling-operator`: sandboxes de `ext/sandbox` gestionados desde Kubernetes, con su CRD y su despliegue | quieres pedir sandboxes con `kubectl` |
| [`postgres.md`](postgres.md) | Conectar tu base de datos: el proxy de credenciales de Postgres, recetas (Docker en el mismo host, LAN/VPC con TLS, Neon, Supabase, RDS), `-upstream`, `-upstream-tls disable` y `-tls-server-name`, el cliente del invitado y los límites | quieres que un agente use tu Postgres sin ver la contraseña |
| [`quickstart-sandbox.md`](quickstart-sandbox.md) | Tu primer sandbox, en inglés: instalar, `kling up`, `kling sbx gateway`, token, la plantilla `python` y el primer sandbox con `curl`, el SDK de Python, el de TypeScript y el shim de E2B | vienes de otro servicio de sandboxes y quieres el camino más corto |
| [`exec-sandbox.md`](exec-sandbox.md) | Sandboxes para agentes de código: `kling sandbox`, `kling exec` en streaming, `kling cp`, plantillas desde snapshot y la puerta `allow_exec` | quieres ejecutar código de un agente sin tocar tu máquina |
| [`von.md`](von.md) | LLM pequeños (SmolLM2, Qwen2.5) servidos desde snapshots dorados con `kling ai model`: uso, diseño, semillas, cifras en Linux y macOS, y el plan de GPU | quieres servir un modelo pequeño con escala a cero |
| [`carga-modelos.md`](carga-modelos.md) | Cómo se mide la carga de un modelo de IA (dorados de `kling ai model add`/`deploy`): qué corre el banco, qué deja (journal, desglose del commit, `service.log`) y qué comprueba antes de dar una cifra por buena | vas a medir o a fiarte de una cifra de carga de un modelo |
| [`despertar.md`](despertar.md) | De réplica dormida a primera respuesta, fase por fase: 152 → 27 ms congelada y 2,2 ms con el nivel pausada, cada palanca con su medida | quieres saber dónde se va el tiempo de un thaw o activar el nivel pausada |
| [`thaw-at-scale.md`](thaw-at-scale.md) | M sesiones MCP a la vez contra N servicios congelados: método, reglas de honestidad, `kling-mcpbench` + `95-thaw-scale.sh` para reproducirlo, y el tope de réplicas del gateway (resultados pendientes de la pasada en el lab) | quieres saber cómo aguanta el despertar una ráfaga de agentes |
| [`aislamiento-por-sesion.md`](aislamiento-por-sesion.md) | Una microVM y un disco por sesión MCP (`kling mcp isolation`): opciones, diseño, coste medido y límites | un servicio persistente lo usan clientes que no deben ver lo que escribieron los otros |
| [`densidad-zram.md`](densidad-zram.md) | Swap comprimido en RAM para densificar el host: cuándo ayuda, cuándo estorba, y el plan de medición antes/después | quieres más microVMs co-residentes sin más RAM |

## Para quien amplía kindling

| Documento | Qué cubre | Léelo si… |
|---|---|---|
| [`extensions.md`](extensions.md) | Escribe una extensión en 10 minutos con [`examples/hello-extension`](../examples/hello-extension): el manifiesto campo a campo (con `companions`), descubrimiento, ganchos, cómo publicarla para `kling plugin install` y lo que el núcleo ofrece | vas a escribir una extensión o quieres entender cómo llega `kling mcp` a su código |
| [`../ext/mcp/README.es.md`](../ext/mcp/README.es.md) · [`../ext/sandbox/README.md`](../ext/sandbox/README.md) | Las extensiones oficiales: servidores MCP bajo demanda y sandboxes multiinquilino | usas `kling plugin install mcp` o `sandbox` |
| [`authz.md`](authz.md) | Autorización por operación en el socket del daemon: identidad por peercred (también por SSH), la política `/etc/kling/authz.json` con roles `admin` y `tenant:<nombre>`, plantillas compartidas, tokens de inquilino y qué ve cada uno | vas a compartir un daemon entre varios usuarios |
| [`api.md`](api.md) | Todas las rutas del daemon, las capacidades (con la versión en que llegó cada una), los códigos de estado de cada ruta, el protocolo de los constructores de imágenes y el proxy al invitado | vas a hablar con el daemon desde otro programa |

## Diseño y auditorías

| Documento | Qué cubre | Léelo si… |
|---|---|---|
| [`docker.md`](docker.md) | kindling y las imágenes de Docker: qué hay (`run -image <ref>`, `-e`, plantillas, copias que duermen), lo que Docker no hace y el caso medido de Hindsight (memoria de agentes por proyecto) | quieres correr una imagen de Docker en kindling, o saber qué gana frente a Docker |
| [`desarrollo-local.md`](desarrollo-local.md) | desarrollo local en el Mac en lugar de Docker Desktop: `kling compose up` (carpetas vivas, puertos en 127.0.0.1, logs juntos), recarga al editar en el host y lo medido frente a Docker | quieres levantar tu stack de desarrollo con kindling |
| [`docker-a-kindling.md`](docker-a-kindling.md) | De Docker a kindling orden por orden (`docker run/ps/exec/logs/stop`, `docker compose up -d/down -v/ps/logs/exec`) y qué pasa con cada clave de un compose sin equivalente | vienes de Docker y quieres saber qué teclear, o un aviso de `compose up` te mandó aquí |
| [`imagenes.md`](imagenes.md) | Imágenes sin root: `internal/imagen` (lo que comparten los constructores en Go) y el constructor `debian` (Debian fijada con paquetes de la receta, lockfile y dm-verity opcional) | quieres construir una imagen en macOS o sin loop, o fijar paquetes de Debian |
| [`three-layers.md`](three-layers.md) | Imágenes por capas (base por familia de runtime + capa de servicio + overlay): diseño, decisiones, y el parque real reimportado — 1300 → 433 MiB | quieres entender `-base`, las familias `node`/`python` o el camino PyPI |
| [`auditoria-estabilidad-2026-08.md`](auditoria-estabilidad-2026-08.md) | La auditoría de estabilidad y determinismo de agosto de 2026, sobre el sistema vivo: el commit prematuro, los seis fallos de robustez, el hasheo que costaba el 67% del despertar, y la prueba de estrés de 142 microVMs | quieres saber por qué v0.4 es 9,5× más rápida bajo carga, o cómo se depuró |
| [`chispa.md`](chispa.md) | Chispa, el clasificador lineal diminuto de `kling ai chispa`: características hasheadas, pesos int16, calibración y umbral por clase, formato `.chispa`, y cómo lo usará la cascada Chispa → VON | quieres clasificar o enrutar algo en microsegundos sin un modelo de lenguaje |
| [`intent.md`](intent.md) | Las tareas de intención del gateway de IA (`"intent"`, `internal/intent`): plantillas → Chispa + Chispa-slots → codificador con puerta; el dominio como esquema JSON o `intent.Domain` en Go | vas a decidir órdenes cortas (intención y huecos) con el gateway |
| [`codificador.md`](codificador.md) | La capa 3 de las tareas de intención: un codificador de frases (multilingual-e5-small, MIT) servido como un VON (kind `embed`), la cabeza `.jenc` en Go, su evaluación honesta, latencia y memoria, y la mejora futura (no aplicada) del ajuste fino con GPU | vas a tocar la capa entre Chispa y el LLM, o a servir embeddings |
| [`CHISPA-EVAL.md`](CHISPA-EVAL.md) | La evaluación de Chispa con 4 304 commits reales frente a la clase mayoritaria y unas reglas: exactitud, macro-F1, ECE, cobertura, y dónde fallan los umbrales | vas a fiarte de un umbral de Chispa |
| [`domotica.md`](domotica.md) · [`domotica-datos.md`](domotica-datos.md) · [`DOMOTICA-EVAL.md`](DOMOTICA-EVAL.md) | El ejemplo de domótica (`kindling-domotica`, un programa aparte en `examples/domotica`): plantillas de la demo → Chispa + Chispa-slots (`.chispas`), los datos libres (MASSIVE, Home Assistant) con su licencia y taxonomía, y su evaluación honesta | vas a tocar la demo de la habitación o la cascada de decisión |
| [`CI-TRIAGE-EVAL.md`](CI-TRIAGE-EVAL.md) | El triaje de fallos de CI de `examples/ci-triage`: Chispa localiza las líneas que explican el fallo en LogChunks (CC BY 4.0) y lo categoriza, VON solo lee el trozo; líneas base, latencia, en proceso frente a microVM, y un dominio que no vio (GitHub Actions) | quieres usar Chispa sobre logs o ver la cascada con un LLM en una tarea nueva |
| [`egress-sni.md`](egress-sni.md) | Diseño, sin implementar, de un modo de salida que filtra por el SNI de TLS sin descifrar (proxy passthrough en el host), para cerrar el límite de `-egress allowlist` con dominios en un CDN o un hosting compartido | te preocupa que `allowlist` filtre por IP y no por nombre |
| [`hallazgos.md`](hallazgos.md) | Notas de campo acumuladas: overlays, ficheros dispersos, namespaces, cgroups, trampas de medición… cada una con su porqué | algo se comporta raro y sospechas que ya le pasó a alguien |

## Más documentos

Los que no entran en una sección de arriba:

| Documento | Qué cubre |
|---|---|
| [`sandbox-api.md`](sandbox-api.md) | La API `/v1` del gateway de sandboxes: autenticación, inquilinos y claves, intérprete de código, entrada HTTP a puertos |
| [`e2b.md`](e2b.md) | El shim compatible con E2B (`kling sbx e2b`): cómo apuntar el SDK y qué operaciones soporta |
| [`opensandbox.md`](opensandbox.md) | El shim compatible con OpenSandbox 1.2.1 (`kling sbx osb`): mapa de imágenes, qué operaciones soporta y cuáles dan 501 |
| [`observabilidad.md`](observabilidad.md) | Trazas y métricas OTLP del gateway de sandboxes y su registro de auditoría |
| [`db.md`](db.md) · [`mysql.md`](mysql.md) | `kling db`: una base Postgres desechable por microVM, y MySQL/MariaDB con su proxy de credenciales |
| [`s3-sigv4.md`](s3-sigv4.md) | S3 y compatibles con el proxy de credenciales (re-firma SigV4) |
| [`grafos.md`](grafos.md) · [`grafos-diseno.md`](grafos-diseno.md) | Grafos de microVMs (app, base, caché con sus aristas) y su diseño |
| [`snapshot-imagen.md`](snapshot-imagen.md) | `kling run -image` restaurando un snapshot de la imagen en lugar de arrancar el kernel |
| [`linux-arm64.md`](linux-arm64.md) | kindling en Linux arm64 (Graviton .metal, Ampere, Raspberry Pi 5) |
| [`imagenes-amd64.md`](imagenes-amd64.md) | Imágenes solo-amd64 en un anfitrión arm64 |
| [`vz-mac-prototipo.md`](vz-mac-prototipo.md) · [`proxy-macos-separado.md`](proxy-macos-separado.md) | El prototipo de `vz` en Mac y el proxy de credenciales en un proceso aparte |
| [`von-cpu.md`](von-cpu.md) | VON en CPU: qué lo hizo más rápido y qué no |
| [`optimizacion-extrema.md`](optimizacion-extrema.md) | Rondas de optimización de freeze y thaw: líneas base, cada cambio medido en A/B y qué garantías conserva |
| [`benchmarks.md`](benchmarks.md) | Cada cifra medida, con su hardware y el script que la reproduce, y la comparación con OpenSandbox con sus salvedades (en inglés) |
| [`ai-gateway.md`](ai-gateway.md) | El gateway de IA (`kling ai`): muchos modelos listos, ninguno encendido 24/7 |
| [`chispa-serverless.md`](chispa-serverless.md) | Chispa serverless: una tarea, un dorado, cero coste ocioso |
| [`mejora-continua.md`](mejora-continua.md) | Mejora continua: que Chispa aprenda lo que otros resolvieron por él |
| [`db-golden.md`](db-golden.md) · [`db-engines.md`](db-engines.md) · [`db-ask.md`](db-ask.md) · [`db-ci.md`](db-ci.md) | `kling db`: el Postgres dorado, Redis/SQLite/FerretDB, preguntas en lenguaje natural a una copia y una base desechable por PR |
| [`cow.md`](cow.md) · [`cifrado.md`](cifrado.md) · [`compartir.md`](compartir.md) | Discos copy-on-write para `run -from`, cifrado en reposo y carpetas compartidas |
| [`backend-vz.md`](backend-vz.md) · [`backend-hv.md`](backend-hv.md) | Los backends nativos de macOS: el contrato con `kling-vz` y `kling-hv` (Hypervisor.framework) |
| [`consola.md`](consola.md) | La consola web del gateway |
| [`demo-domotica.md`](demo-domotica.md) | La habitación de demo, manejada con órdenes de voz |

## Notas de release

| | |
|---|---|
| [`../CHANGELOG.md`](../CHANGELOG.md) | Todas las versiones, resumidas |
| [`archivo-repos.md`](archivo-repos.md) | Qué se hizo con los repos viejos kindling-mcp y kindling-sandbox al traerlos a `ext/`, y los pasos para archivarlos |
| [`RELEASE-v0.3.0.md`](RELEASE-v0.3.0.md) | v0.3.0 con tablas comparativas: réplicas, MMDS, allowlist, Mac arm64 |
| [`RELEASE-v0.2.0.md`](RELEASE-v0.2.0.md) | v0.2.0 con tablas comparativas: `kling up`, token, volúmenes |

## Seguridad

El modelo de amenaza, las barreras y — sobre todo — lo que NO está resuelto:
[`../SECURITY.md`](../SECURITY.md).
