package config

// DefaultJSON is the canonical config.json template written by `--install`.
const DefaultJSON = `{
  "execution": {
    "mode": "command",
    "process_existing_on_start": true
  },
  "watch_directory": "./in",
  "processed_directory": "./processed",
  "error_directory": "./error",
  "pdf_output_directory": "./pdf",
  "logs_directory": "./logs",
  "attachments_directory": "./attachments",
  "database_path": "./logs/einvoice.db",
  "auth_url": "https://facturaeb2c.b2clogin.com/facturaeb2c.onmicrosoft.com/oauth2/v2.0/token",
  "policy": "B2C_1A_FE_CLIENT_CREDENTIALS_V30_DEV",
  "saas_tenant_id": "",
  "api_key": "",
  "grant_type": "client_credentials",
  "client_id": "<TU_CLIENT_ID>",
  "client_secret": "<TU_CLIENT_SECRET>",
  "scope": "https://facturaeb2c.onmicrosoft.com/client-api/.default",
  "emission_base_url": "https://api-test.facturae.com.co/api/v1/emision/envieDocumento",
  "nit": 830052568,
  "configuracion": "default",
  "timeout_seconds": 30,
  "max_retries": 3,
  "pdf_wait_seconds": 60
}
`
