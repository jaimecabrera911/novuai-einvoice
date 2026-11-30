# Rol y Objetivo
Actúa como un Arquitecto de Software Senior especializado en integraciones B2B, sistemas de facturación electrónica (DIAN Colombia) y desarrollo de servicios resilientes en consola (CLI / Daemon). 

Tu objetivo es diseñar y desarrollar una aplicación de terminal (CLI) completa, modular y lista para producción cuyo propósito es procesar archivos XML de facturación electrónica, autenticar contra Azure B2C, enviar los documentos a una API REST, gestionar las respuestas y descargar comprobantes (PDF).

La aplicación debe soportar **dos modos de ejecución configurables**: un modo automático de vigilancia continua de directorio (`watcher`) y un modo manual bajo demanda mediante comandos en terminal (`command`).

---

# Stack Tecnológico
*(Nota: Indica aquí tu lenguaje preferido, por ejemplo: Python 3.11+, .NET 8, Node.js/TypeScript o Go. Si no se especifica, impleméntalo en Python 3.11+ utilizando `watchdog`, `typer` o `argparse` para CLI, `httpx`/`requests`, `pydantic` y `rich` para logs en consola).*

---

# Arquitectura y Requerimientos Funcionales

## 1. Archivo de Configuración (`config.json`)
La aplicación debe leer toda su parametrización desde un archivo `config.json` en la raíz (validando su estructura y tipos al iniciar). Debe contener:

- **Modo de Operación (`execution`):**
  - `mode`: `"watcher"` | `"command"` *(Define si la app arranca vigilando el directorio continuamente o si espera ejecución explícita por comando/CLI)*.
  - `process_existing_on_start`: `true` *(En modo `watcher`, indica si debe procesar los XML que ya estaban en la carpeta antes de arrancar)*.
- **Rutas de directorios:**
  - `watch_directory`: Ruta donde llegan o se depositan los archivos `.xml`.
  - `processed_directory`: Ruta donde se moverán los `.xml` enviados exitosamente.
  - `error_directory`: Ruta donde se moverán los `.xml` que fallen por error de validación o rechazo de la API.
  - `pdf_output_directory`: Ruta donde se descargarán y guardarán los PDF generados.
  - `logs_directory`: Ruta para almacenar los registros de auditoría y respuestas JSON.
- **Credenciales y Autenticación (OAuth2 Client Credentials):**
  - `auth_url`: `https://facturaeb2c.b2clogin.com/facturaeb2c.onmicrosoft.com/oauth2/v2.0/token`
  - `policy`: `B2C_1A_FE_CLIENT_CREDENTIALS_V30_DEV`
  - `saas_tenant_id`: `""` *(Configurable)*
  - `api_key`: `""` *(Configurable)*
  - `grant_type`: `client_credentials`
  - `client_id`: `<TU_CLIENT_ID>`
  - `client_secret`: `<TU_CLIENT_SECRET>`
  - `scope`: `https://facturaeb2c.onmicrosoft.com/client-api/.default`
- **Configuración de Emisión:**
  - `emission_base_url`: `https://api-test.facturae.com.co/api/v1/emision/envieDocumento`
  - `nit`: `830052568`
  - `configuracion`: `default`
  - `timeout_seconds`: `30`
  - `max_retries`: `3`

## 2. Modos de Ingesta (Dual Mode Engine)
El núcleo de procesamiento de facturas (`InvoiceProcessor`) debe estar desacoplado del disparador (trigger) para soportar los dos modos definidos en `config.json`:

### Opción A: Modo Vigilancia Continua (`"mode": "watcher"`)
- Al ejecutar el programa sin argumentos, lee `config.json`, detecta `"mode": "watcher"` e inicia un servicio continuo que vigila `watch_directory` en tiempo real en busca de nuevos archivos `.xml`.
- **Control de archivo en escritura:** Implementa un mecanismo de espera/verificación (debounce o bloqueo de lectura exclusiva) para asegurar que un sistema externo (ERP) haya terminado de escribir el `.xml` antes de leerlo.
- Si `process_existing_on_start` es `true`, procesa en cola los `.xml` pendientes antes de quedar escuchando nuevos eventos.

### Opción B: Modo Comando / Bajo Demanda (`"mode": "command"`)
- Cuando `config.json` está configurado en `"mode": "command"` (o cuando el usuario invoca explícitamente los subcomandos CLI), la aplicación **no** se queda escuchando infinitamente, sino que ejecuta la acción solicitada y termina con un código de salida estándar (`0` éxito, `1` error), o bien ofrece un menú/prompt interactivo en consola para notificar la carga.
- Debe soportar los siguientes comandos en terminal:
  1. `app process --file <nombre_o_ruta.xml>`: Notifica al programa que se cargó un documento específico en `watch_directory` (o una ruta directa) y lo envía inmediatamente.
  2. `app process --all`: Escanea `watch_directory`, procesa todos los archivos `.xml` cargados en ese momento y finaliza.
  3. `app interactive` *(opcional si se ejecuta sin flags en modo `command`)*: Inicia una sesión interactiva en terminal donde el usuario puede presionar una tecla (ej. `[Enter]`) o escribir el nombre del archivo recién depositado en el directorio para disparar el envío.
- *Nota:* Se debe permitir sobreescribir el `mode` del `config.json` mediante un flag de terminal (ej. `app start --mode watcher` o `app start --mode command`).

## 3. Gestión Inteligente de Token (Auth Service)
- Realizar una petición `POST` con `Content-Type: application/x-www-form-urlencoded` enviando los query params (`p`, `saasTenantId`, `apiKey`) y el body URL-encoded (`grant_type`, `client_id`, `client_secret`, `scope`). *Omitir cookies de sesión.*
- **Caché de Token:** En modo `watcher` (o al procesar múltiples archivos con `--all`), almacenar el `access_token` en memoria junto con su expiración (`expires_in` / `expires_on`). Reutilizarlo mientras sea válido y renovarlo automáticamente si faltan menos de 60 segundos para que expire o si la API devuelve `401 Unauthorized`.

## 4. Envío de Factura Electrónica (API Client)
- Leer el contenido crudo (UTF-8) del archivo `.xml` con estructura `<Fe>...</Fe>`.
- Realizar `POST` a `{emission_base_url}?nit={nit}&configuracion={configuracion}`.
- Headers requeridos:
  - `Content-Type: application/xml`
  - `Accept: application/json`
  - `Authorization: Bearer {access_token}`

## 5. Manejo de Respuestas Exitosas y Descarga de PDF
Cuando la API responda HTTP 200 y `"succeeded": true`:
1. Extraer `id` (ej. `SETT100065`), `cufe`, `trackId`, `statusMessage` y `urlPdf`.
2. **Descarga del PDF:** Realizar un HTTP GET inmediato a `urlPdf` (enlace temporal prefirmado de S3) y guardar el archivo binario en `pdf_output_directory` con el formato `{id}_{nombre_original}.pdf` (ej. `SETT100065_factura01.pdf`).
3. Guardar una copia del JSON de respuesta en `logs_directory` (ej. `{id}_response.json`).
4. Mover el archivo `.xml` original desde `watch_directory` hacia `processed_directory`.
5. Mostrar un resumen visual limpio en la terminal (Estado, Factura ID, CUFE, Ruta local del PDF).

## 6. Global Exception Handler & Resiliencia
Implementa un manejador centralizado de excepciones que capture, clasifique y registre los errores de forma uniforme en ambos modos:
- **Errores de Red / Timeout / HTTP 5xx:** Reintentos automáticos con *Exponential Backoff* hasta `max_retries`.
- **Errores de Negocio / HTTP 400 / `"succeeded": false`:** Capturar `reasonMessage`, `statusMessage` y el arreglo `messages`. Guardar un archivo `{nombre}_error.json` en `logs_directory` y mover el XML a `error_directory` para evitar reprocesamientos fallidos.
- **Archivo no encontrado (Modo Command) o XML Malformado:** Validar existencia y sintaxis XML antes de llamar a la API; reportar error claro en consola y mover a `error_directory` si el archivo existe pero está corrupto.
- **Fallo en descarga de PDF:** Si la factura fue autorizada (`succeeded: true`), pero falla la descarga de `urlPdf`, mover el XML a `processed_directory` (ya está autorizada en DIAN) y emitir una alerta crítica con la URL para descarga manual.

---

# Contratos de Datos (Referencias Exactas)

### Respuesta de Autenticación (200 OK):
```json
{
    "access_token": "eyJhbGci...",
    "token_type": "Bearer",
    "not_before": 1796054452,
    "expires_in": 3600,
    "expires_on": 1796058052,
    "resource": "71689393-47b4-44f2-8d65-00e73e78178e"
}
```

### Respuesta de Emisión Exitosa (200 OK):
```json
{
    "trackId": "c14b469f1d89c0c04180b1066d1da8f3",
    "reasonMessage": null,
    "statusMessage": "Procesado Correctamente., La Factura electrónica SETT100065, ha sido autorizada.",
    "reason": "Operación exitosa",
    "tipoDocumento": 380,
    "id": "SETT100065",
    "cufe": "477e755d4686a44ffafcc27fc6535c1a8e700fd574d5df780043c1b3f6ff1fdf7b657f9dc8a293dcddf85663489e6b25",
    "urlPdf": "https://s3.amazonaws.com/storage.facturae.com.co/doc_n830052568_t380_fsett100065.pdf?...",
    "urlUbl": "https://facturaeteststorage.blob.core.windows.net/emision/...",
    "urlResponse": "https://facturaeteststorage.blob.core.windows.net/emision/...",
    "trackIdOrigen": null,
    "qrData": "NumFac: SETT100065...",
    "operationId": null,
    "succeeded": true,
    "reasonCode": {
        "value": 0,
        "description": "Undefined"
    },
    "messages": []
}
```

---

# Entregables Esperados
1. **Estructura de carpetas del proyecto** (separando claramente el motor `core/processor` de los disparadores `triggers/watcher` y `triggers/cli`).
2. **Archivo `config.example.json`** completo con la sección `execution` configurada.
3. **Código fuente completo** de todos los módulos aplicando principios SOLID y tipado estricto.
4. **Guía rápida de uso en terminal** mostrando ejemplos exactos de ejecución tanto en modo `watcher` como ejecutando comandos para notificar archivos cargados (`--file`, `--all` y modo interactivo).