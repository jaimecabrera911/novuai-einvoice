# novu-einvoice

CLI en Go para procesar XML de facturación electrónica (DIAN Colombia): autentica
contra Azure B2C, envía el documento a la API de emisión, guarda el PDF y el JSON
de auditoría y clasifica el XML en `processed/` o `error/`.

Dos disparadores sobre el mismo motor: **watcher** continuo y **command** bajo
demanda. Solo stdlib de Go 1.25, un binario, sin cgo.

## Requisitos

- Go 1.25+ (probado con 1.25.4, windows/amd64).

## Build

```bash
go build -o bin/novu-einvoice.exe ./cmd/novu-einvoice
go vet ./... && go test ./...
```

**Sin compilar** (recompila y ejecuta en ~1 s en caliente):

```bash
go run ./cmd/novu-einvoice list
go run ./cmd/novu-einvoice process --all --dry-run
go run ./cmd/novu-einvoice --config C:\apps\config.json process --file fe-001.xml
```

`go run` no es el punto de entrada de la raíz (`main` está en `cmd/novu-einvoice`),
así que `go run .` falla: hay que indicar el paquete. Y **traduce cualquier salida
distinta de 0 a `1`**, imprimiendo el real como `exit status N`: para probar los
códigos `1`/`2`/`3` use el binario compilado o `go test`.

## Configuración

```bash
cp config.example.json config.json   # config.json está en .gitignore
```

`config.json` se valida al arrancar con **modo estricto**: una clave desconocida
(un typo como `watch_directoy`) aborta con el nombre exacto del campo. Los cinco
directorios se crean si no existen.

- Rutas **relativas** se resuelven contra el directorio del `config.json`, no
  contra el CWD (necesario si lo lanza el Programador de tareas).
- Variables de entorno que **ganan** sobre el archivo: `NOVU_CLIENT_ID`,
  `NOVU_CLIENT_SECRET`, `NOVU_API_KEY`, `NOVU_SAAS_TENANT_ID`, `NOVU_MODE`,
  `NOVU_CONFIG`.
- `execution.mode`: `watcher` | `command` (si falta, `command`, para no quedar
  vigilando por accidente).
- `timeout_seconds` (default 30, rango 1–300), `max_retries` (default 3, rango
  0–10; son **reintentos extra**, no intentos totales) y `pdf_wait_seconds`
  (default 60, rango 0–600; `0` = un solo intento de descarga del PDF).

## Uso

```bash
# Modo vigilancia continua (usa execution.mode del config)
novu-einvoice start
novu-einvoice start --mode watcher          # sobreescribe el config
novu-einvoice                                # sin argumentos: sigue execution.mode

# Enviar un archivo concreto y terminar
novu-einvoice process --file factura01.xml   # busca primero en watch_directory
novu-einvoice process --file C:\erp\out\factura01.xml

# Procesar todo lo cargado y terminar
novu-einvoice process --all

# Saber qué hay pendiente y cuál enviar (no autentica, no envía, no mueve)
novu-einvoice list
novu-einvoice list --names      # solo los nombres enviables, uno por línea

# Recuperar comprobantes que no se pudieron descargar (no autentica ni envía)
novu-einvoice pdf --pending
novu-einvoice pdf --id SETT100066

# Validar config + XML sin autenticar ni enviar
novu-einvoice process --all --dry-run

# Menú: Enter=todo · nº=archivo · nombre=archivo · r=refrescar · q=salir
novu-einvoice interactive

# Otra configuración
novu-einvoice --config C:\apps\config.json process --all
```

### `list`

Muestra los XML de `watch_directory` en orden FIFO (mtime) con el estado que
deduce de la misma evidencia que usa el motor: hash contra el ledger y
validación `<Fe>`. Termina con el comando exacto a ejecutar.

```
Pendientes en C:\apps\in (2):

  #    ARCHIVO      ESTADO                  TAMAÑO  MODIFICADO
  1    fe-001.xml   listo para enviar        42 B  hace 2s
  2    fe-002.xml   XML inválido: no enviar  13 B  hace 5s
       XML malformado: XML syntax error on line 1: unexpected EOF

Enviar:  novu-einvoice process --file fe-001.xml
```

| Estado | Significado |
| --- | --- |
| `listo para enviar` | Bien formado, raíz `<Fe>`, hash no registrado |
| `vacío / en escritura` | Tamaño 0: el ERP aún escribe |
| `ilegible (¿en uso?)` | Bloqueado por otro proceso |
| `ya autorizado: NO reenviar` | Hash `authorized` en el ledger |
| `ya rechazado con este contenido` | Mismo hash fue rechazado antes |
| `resultado desconocido: verificar` | Hash en cuarentena (`ambiguous`) |
| `XML inválido: no enviar` | No parsea o la raíz no es `<Fe>` |

`list --names` imprime solo los enviables, sin decoración: pensado para
`for f in $(novu-einvoice list --names)`. Sale con `0` siempre que el listado
funcione (es informativo); `2` si la configuración es inválida.

### `pdf`

El comprobante no siempre está en S3 cuando llega el `200`: el emisor lo publica
segundos después. `process` reintenta la descarga dentro de
`pdf_wait_seconds` (default 60, `0` = un solo intento); lo que no llegue a
tiempo se puede completar después, mientras la firma siga vigente (1 h):

```bash
novu-einvoice pdf --pending        # solo los que faltan
novu-einvoice pdf --id SETT100066  # uno concreto, informa si ya estaba
```

```
✅ SETT100066    pdf/SETT100066_fe-002.pdf   201823 B
❌ SETT100065    (firma caducada (expiró 14:32): descargue el PDF desde el portal)
```

No autentica, no hace POST, no mueve XML y no escribe el ledger. El estado
pendiente se deriva del ledger (`state=authorized` + `url_pdf`) y del archivo en
`pdf_output_directory`, sin campos nuevos. Una URL con `Expires` vencido no
gasta ni una petición.

Códigos: `0` todo resuelto · `1` algún PDF irrecuperable · `2` uso/config.

### Códigos de salida

| Código | Significado |
| --- | --- |
| `0` | Todo procesado (o nada que procesar) |
| `1` | Al menos un archivo falló (`--all` no aborta: procesa el lote entero) |
| `2` | Flags inválidos o configuración inválida |
| `3` | Autenticación irrecuperable |

### Salida en consola

Cada archivo procesado imprime su `id`, el `status=` devuelto por el API (solo en
respuestas `200`) y el `cufe` completo; los replays muestran el `status=` guardado
en el ledger, sin volver a llamar al emisor.

En un terminal real la salida usa color y emojis (`✅` éxito, `❌` fallo, `!`
advertencias, niveles `INFO`/`WARN`/`ERROR` coloreados). Se apaga solo:

- al **redirigir** stdout/stderr a un archivo o tubería (queda ASCII plano, apto
  para el `.log` de la tarea programada o para `grep`),
- con `NO_COLOR=1` (convención estándar),
- con `TERM=dumb`.

En Windows se habilita `ENABLE_VIRTUAL_TERMINAL_PROCESSING` sobre el handle de
consola; si el terminal no lo soporta, la salida queda en ASCII sin romper nada.

## Qué hace por archivo

1. Espera estabilidad (`size` y `mtime` sin cambios en dos observaciones):
   evita leer un XML a medio escribir. Un archivo de **0 bytes sin cambios
   durante 1 s** se descarta ahí mismo con `archivo vacío (0 bytes sin cambios
   en 1s): copia o escritura incompleta`, sin gastar los 15 s del timeout. Si el
   `mtime` cambia sin cambiar el tamaño, el mensaje lo distingue (antivirus o
   sincronización tocando el archivo) y el XML **no** se mueve: se reintenta.
2. `sha256` → consulta `logs/ledger.jsonl`. Si el hash ya está `authorized`, **no
   se envía**, se completa el PDF/move y se marca como replay.
3. Valida XML bien formado con raíz `<Fe>`.
4. Token B2C (caché en memoria; renueva a falta de 60 s o tras un 401).
5. `POST {emission_base_url}?nit=…&configuracion=…` con `Authorization: Bearer`.
6. Con `200` + `succeeded: true`: guarda `logs/{id}_response.json`, descarga
   `urlPdf` a `pdf_output_directory/{id}_{nombre}.pdf` y mueve el XML a
   `processed_directory`. Si ese PDF **ya existe** (replay o XML que vuelve) se
   reutiliza: no se descarga otra vez ni se duplica el archivo. El
   `statusMessage` del API se muestra como `status=…` en consola y en el log, y
   se guarda en el ledger para que un replay lo siga mostrando.
7. Rechazo (`4xx` / `succeeded:false`): `logs/{nombre}_error.json` y XML a
   `error_directory`. El mensaje sale de `reasonMessage`, `statusMessage` o
   `reason` (en ese orden): el API responde `200` con `succeeded:false` y las dos
   primeras claves en `null`, así que se reporta `rechazado por la API: <reason>`
   sin volcar el JSON crudo (queda completo en `body` del artefacto). Los
   `messages` con `null` se descartan.

## Reintentos y cuarentena

`POST /envieDocumento` **no es idempotente**. Reintentar tras un timeout puede
emitir una segunda factura real, así que solo se reintenta cuando la petición
demostrablemente no llegó al emisor (traza `httptrace.GotConn`):

| Fallo | Tratamiento |
| --- | --- |
| DNS / connect / TLS / 429 / 502 / 503 / 504 | Reintento con backoff `min(500 ms·2ⁿ, 8 s)` hasta `max_retries` |
| 401 | Invalida el token, renueva y reintenta **una** vez. Si vuelve a fallar, el emisor no acepta el token: el XML queda en `watch_directory` y el proceso sale con `3` |
| Timeout de respuesta / reset / 500 / 200 ilegible | **Cuarentena**: `logs/{nombre}_ambiguous.json`, XML a `error_directory`, alerta crítica, sin reenvío |
| PDF `404 NoSuchKey` (aún no publicado) | Reintento dentro de `pdf_wait_seconds`, tope 12 intentos |
| PDF `403` (firma/caducidad/política) | Terminal: sin reintento, se informa el código S3 |

En `error_directory` quedan el XML y el JSON con la evidencia; verifique en el
portal antes de reenviar a mano.

Observado en el ambiente de pruebas: reenviar un documento ya emitido devuelve
`succeeded: true` con `statusMessage: "Documento procesado anteriormente."`, es
decir el emisor deduplica por documento. Aun así la cuarentena se mantiene: un
`succeeded: true` no distingue "ya existía" de "recién emitida", y el costo de
equivocarse es una factura duplicada ante la DIAN.

Si el PDF falla después de una autorización, el XML **sí** se mueve a
`processed_directory` (la factura ya existe ante la DIAN) y se imprime la URL
para descarga manual.

## Artefactos

| Ruta | Contenido |
| --- | --- |
| `logs/ledger.jsonl` | `{sha256, state, id, cufe, url_pdf, status_message, updated}`; `authorized` bloquea reenvíos |
| `logs/{id}_response.json` | Respuesta cruda de la API |
| `logs/{nombre}_error.json` | Rechazo o XML malformado |
| `logs/{nombre}_ambiguous.json` | Resultado desconocido (cuarentena) |
| `pdf/{id}_{nombre}.pdf` | Comprobante descargado |
| `processed/`, `error/` | XML clasificados (colisión de nombres → sufijo `_2`, nunca sobrescribe) |

## Windows: tarea programada

```bat
schtasks /Create /TN "Novu FE Watcher" /SC ONLOGON /RL HIGHEST /F ^
  /TR "cmd /c \"C:\apps\novu-einvoice.exe\" --config \"C:\apps\config.json\" start >> \"C:\apps\logs\stdout.log\" 2>&1"
```

`schtasks` no ofrece "reiniciar si el proceso falla"; si lo necesita, edite la
tarea en el Programador de tareas (pestaña *Configuración*). El watcher usa
polling (1 s) porque `fsnotify` no entrega eventos en carpetas SMB/Azure Files,
que es donde suele dejar los XML el ERP.

## Datos de ejemplo y qué se sube al repositorio

`examples/fe-example.xml` reproduce la **estructura** del formato de integración
(`<Fe>…</Fe>`) con datos ficticios: NIT, razón social, dirección, email y valores
son inventados. Sirve para validar el parseo y ver la CLI sin credenciales:

```bash
novu-einvoice process --file examples/fe-example.xml --dry-run
```

El API lo **rechazará** (`succeeded:false`) porque el NIT del emisor no es el de
las credenciales: es un ejemplo de formato, no una factura emitible.

Nunca se versionan facturas reales. El `.gitignore` ignora el contenido de los
directorios de trabajo y conserva solo el marcador de cada uno:

| Se sube | Se ignora |
| --- | --- |
| `in/.gitkeep`, `processed/.gitkeep`, `error/.gitkeep`, `pdf/.gitkeep`, `logs/.gitkeep` | todo lo demás dentro de esos directorios (`*.xml`, PDFs, `ledger.jsonl`, artefactos JSON) |
| `config.example.json` | `config.json` (credenciales) |
| `examples/fe-example.xml` | `bin/`, `*.exe` |

Los `.gitkeep` solo funcionan porque el patrón ignora `in/*` (el contenido) y no
`in/` (el directorio): al excluir el directorio completo, git no permite
re-incluir nada dentro.

## Publicar en GitHub

```bash
git init
git add -A
git status --short        # config.json y los XML de in/ NO deben aparecer
git commit -m "feat: CLI de facturación electrónica"
git branch -M main
git remote add origin https://github.com/<usuario>/<repo>.git
git push -u origin main
```

Antes del primer `push`, `git status --short` debe mostrar solo código, docs,
`config.example.json`, `examples/` y los `.gitkeep`. Si aparece `config.json`,
algún `.xml` de `in/` o `logs/`, el `.gitignore` no se está aplicando: revise que
el archivo esté en la raíz y sin `git add -f`.

## Compilar para Windows y Linux

Go puro, sin cgo: el mismo `go build` genera el binario de otra plataforma. No
hace falta Docker ni una máquina Linux.

**La forma corta** — un script que genera los tres y te deja la tabla de salida.
Hay uno por shell, con los mismos targets y la misma salida:

```powershell
# Windows (PowerShell)
.\build.ps1                      # windows/amd64 + linux/amd64 + linux/arm64
.\build.ps1 -Target windows      # solo el .exe de esta máquina
.\build.ps1 -Target linux        # solo linux/amd64
.\build.ps1 -Target linux-arm64  # solo linux/arm64
```

```bash
# Linux / macOS / Git Bash
sh build.sh                      # las tres plataformas
sh build.sh linux                # solo linux/amd64
sh build.sh linux-arm64          # solo linux/arm64
sh build.sh windows              # solo windows/amd64
OUT=dist sh build.sh             # otro directorio de salida
```

`build.sh` está versionado con `eol=lf` (`.gitattributes`), así que no se rompe
al clonar desde Windows. Si el bit de ejecución no sobrevivió al checkout,
`sh build.sh` funciona igual; o `chmod +x build.sh` una vez.

```
-> windows/amd64  bin\novu-einvoice.exe
-> linux/amd64  bin\novu-einvoice-linux-amd64
-> linux/arm64  bin\novu-einvoice-linux-arm64

Name                        MB
----                        --
novu-einvoice-linux-amd64 6,13
novu-einvoice-linux-arm64 5,69
novu-einvoice.exe         6,32
```

Si Windows bloquea el script por política de ejecución:
`powershell -ExecutionPolicy Bypass -File .\build.ps1`.

**A mano** (si prefieres ver cada comando o estás en Linux/macOS):

**bash / Git Bash / WSL:**

```bash
# Windows x64 (la máquina del ERP)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o bin/novu-einvoice.exe ./cmd/novu-einvoice

# Linux x64 (servidor, contenedor, CI)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" \
  -o bin/novu-einvoice-linux-amd64 ./cmd/novu-einvoice

# Linux ARM64 (Graviton, ARM)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" \
  -o bin/novu-einvoice-linux-arm64 ./cmd/novu-einvoice
```

**PowerShell** (las variables con prefijo `VAR=valor cmd` **no** funcionan ahí):

```powershell
$env:CGO_ENABLED="0"; $env:GOOS="windows"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w" -o bin/novu-einvoice.exe ./cmd/novu-einvoice

$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w" -o bin/novu-einvoice-linux-amd64 ./cmd/novu-einvoice

Remove-Item Env:GOOS, Env:GOARCH, Env:CGO_ENABLED   # volver al host
```

| Destino | Salida | Tamaño típico |
| --- | --- | --- |
| windows/amd64 | `bin/novu-einvoice.exe` (PE32+) | 6.3 MB |
| linux/amd64 | `bin/novu-einvoice-linux-amd64` (ELF estático) | 6.3 MB |
| linux/arm64 | `bin/novu-einvoice-linux-arm64` (ELF estático) | 6.0 MB |

Notas:

- `CGO_ENABLED=0` garantiza un ELF **estáticamente enlazado**: corre en cualquier
  distro, incluida Alpine. Sin él, la compilación cruzada falla o arrastra libc.
- `-trimpath -ldflags="-s -w"` quita rutas locales y símbolos: 9.2 MB → ~6.3 MB.
- Al copiar el binario Linux desde Windows pierde el bit de ejecución:
  `chmod +x novu-einvoice-linux-amd64` antes de correrlo.
- Verificar sin ejecutar: `file bin/novu-einvoice.exe` (PE32+),
  `file bin/novu-einvoice-linux-amd64` (ELF 64-bit, statically linked, stripped).

## Estructura

```
cmd/novu-einvoice/     main: os.Exit(cli.Run(...))
internal/cli/          disparador command, flags, reporte y códigos de salida
internal/watcher/      disparador continuo (polling, cooldown de reintentos)
internal/processor/    motor: una función Process por archivo, sin estado global
internal/api/          emisión + descarga de PDF, taxonomía de errores
internal/auth/         token B2C con caché y margen de 60 s
internal/ledger/       ledger sha256 append-only
internal/fsx/          estabilidad, move con colisión/cruce de volumen, nombres
internal/config/       carga estricta, defaults, validación, rutas
```

`internal/` impide que otros módulos importen estos paquetes: todo es privado del
binario por diseño.
