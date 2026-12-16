package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

const validJSON = `{
  "execution": {"mode": "watcher", "process_existing_on_start": true},
  "watch_directory": "./in",
  "processed_directory": "./processed",
  "error_directory": "./error",
  "pdf_output_directory": "./pdf",
  "logs_directory": "./logs",
  "auth_url": "https://example.com/oauth2/v2.0/token",
  "policy": "B2C_1A_POLICY",
  "saas_tenant_id": "",
  "api_key": "",
  "grant_type": "client_credentials",
  "client_id": "cid",
  "client_secret": "secret",
  "scope": "https://example.com/.default",
  "emission_base_url": "https://api.example.com/api/v1/emision/envieDocumento",
  "nit": 830052568,
  "configuracion": "default",
  "timeout_seconds": 30,
  "max_retries": 3
}`

func TestLoadValidResolvesRelativePaths(t *testing.T) {
	path := writeConfig(t, validJSON)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !filepath.IsAbs(cfg.WatchDirectory) {
		t.Fatalf("watch_directory debe ser absoluta: %q", cfg.WatchDirectory)
	}
	if want := filepath.Join(filepath.Dir(path), "in"); cfg.WatchDirectory != want {
		t.Fatalf("watch_directory = %q, se esperaba %q", cfg.WatchDirectory, want)
	}
	if cfg.Execution.Mode != ModeWatcher {
		t.Fatalf("mode = %q", cfg.Execution.Mode)
	}
	if cfg.Timeout().Seconds() != 30 {
		t.Fatalf("timeout = %s", cfg.Timeout())
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	body := strings.Replace(validJSON, `"watch_directory": "./in"`, `"watch_directoy": "./in"`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("se esperaba error de campo desconocido, se obtuvo %v", err)
	}
}

func TestLoadRejectsMissingSecret(t *testing.T) {
	body := strings.Replace(validJSON, `"client_secret": "secret"`, `"client_secret": ""`, 1)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "client_secret") {
		t.Fatalf("se esperaba error de client_secret, se obtuvo %v", err)
	}
}

func TestEnvOverridesConfig(t *testing.T) {
	t.Setenv(EnvClientSecret, "from-env")
	t.Setenv(EnvMode, "command")
	body := strings.Replace(validJSON, `"client_secret": "secret"`, `"client_secret": ""`, 1)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ClientSecret != "from-env" {
		t.Fatalf("client_secret = %q", cfg.ClientSecret)
	}
	if cfg.Execution.Mode != ModeCommand {
		t.Fatalf("mode = %q", cfg.Execution.Mode)
	}
}

func TestDefaultsAndValidationErrors(t *testing.T) {
	body := `{
	  "execution": {},
	  "watch_directory": "in",
	  "processed_directory": "processed",
	  "error_directory": "error",
	  "pdf_output_directory": "pdf",
	  "logs_directory": "logs",
	  "auth_url": "https://example.com/token",
	  "policy": "p",
	  "client_id": "cid",
	  "client_secret": "s",
	  "scope": "sc",
	  "emission_base_url": "https://api.example.com/emit",
	  "nit": 1
	}`
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Execution.Mode != ModeCommand {
		t.Fatalf("mode por defecto = %q, se esperaba command", cfg.Execution.Mode)
	}
	if cfg.GrantType != "client_credentials" || cfg.TimeoutSeconds != 30 || cfg.MaxRetries != 3 {
		t.Fatalf("defaults incorrectos: %+v", cfg)
	}

	bad := strings.Replace(body, `"nit": 1`, `"nit": 0`, 1)
	_, err = Load(writeConfig(t, bad))
	if err == nil || !strings.Contains(err.Error(), "nit") {
		t.Fatalf("se esperaba error de nit, se obtuvo %v", err)
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	cfg := &Config{Execution: Execution{Mode: "otro"}}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("se esperaba error")
	}
	msg := err.Error()
	for _, want := range []string{"execution.mode", "watch_directory", "auth_url", "client_secret", "emission_base_url", "nit"} {
		if !strings.Contains(msg, want) {
			t.Errorf("el mensaje no menciona %q:\n%s", want, msg)
		}
	}
}

func TestPDFWaitSeconds(t *testing.T) {
	// Ausente → default 60 s.
	cfg, err := Load(writeConfig(t, validJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.PDFWait(); got != 60*time.Second {
		t.Fatalf("default pdf_wait = %s", got)
	}

	// Explícito.
	withValue := strings.Replace(validJSON, `"max_retries": 3`, `"max_retries": 3, "pdf_wait_seconds": 120`, 1)
	cfg, err = Load(writeConfig(t, withValue))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.PDFWait(); got != 120*time.Second {
		t.Fatalf("pdf_wait = %s", got)
	}

	// 0 desactiva la espera (un intento) y es válido.
	zero := strings.Replace(validJSON, `"max_retries": 3`, `"max_retries": 3, "pdf_wait_seconds": 0`, 1)
	cfg, err = Load(writeConfig(t, zero))
	if err != nil {
		t.Fatalf("0 debe ser válido: %v", err)
	}
	if got := cfg.PDFWait(); got != 0 {
		t.Fatalf("pdf_wait = %s, se esperaba 0", got)
	}

	// Fuera de rango.
	bad := strings.Replace(validJSON, `"max_retries": 3`, `"max_retries": 3, "pdf_wait_seconds": 700`, 1)
	if _, err := Load(writeConfig(t, bad)); err == nil || !strings.Contains(err.Error(), "pdf_wait_seconds") {
		t.Fatalf("se esperaba error de rango, se obtuvo %v", err)
	}
}

func TestDatabasePathDefaultAndExplicit(t *testing.T) {
	cfg, err := Load(writeConfig(t, validJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantDefault := filepath.Join(cfg.LogsDirectory, "einvoice.db")
	if cfg.DatabasePath != wantDefault {
		t.Fatalf("default DatabasePath = %q, want %q", cfg.DatabasePath, wantDefault)
	}

	custom := strings.Replace(validJSON, `"logs_directory": "./logs"`, `"logs_directory": "./logs", "database_path": "./data/custom.db"`, 1)
	cfg, err = Load(writeConfig(t, custom))
	if err != nil {
		t.Fatalf("Load custom: %v", err)
	}
	wantCustom := filepath.Join(cfg.Dir, "data", "custom.db")
	if cfg.DatabasePath != wantCustom {
		t.Fatalf("custom DatabasePath = %q, want %q", cfg.DatabasePath, wantCustom)
	}
}

func TestAttachmentsConfigDefaultsAndDerivation(t *testing.T) {
	cfg, err := Load(writeConfig(t, validJSON))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	wantDir := filepath.Join(cfg.Dir, "attachments")
	if cfg.AttachmentsDirectory != wantDir {
		t.Fatalf("AttachmentsDirectory = %q, want %q", cfg.AttachmentsDirectory, wantDir)
	}
	wantURL := "https://api.example.com/api/v1/emision/cargueAdjuntos"
	if got := cfg.ResolvedAttachmentsURL(); got != wantURL {
		t.Fatalf("ResolvedAttachmentsURL = %q, want %q", got, wantURL)
	}

	custom := strings.Replace(validJSON, `"logs_directory": "./logs"`, `"logs_directory": "./logs", "attachments_directory": "./docs/adj", "attachments_url": "https://custom.example.com/upload"`, 1)
	cfg, err = Load(writeConfig(t, custom))
	if err != nil {
		t.Fatalf("Load custom: %v", err)
	}
	if cfg.AttachmentsDirectory != filepath.Join(cfg.Dir, "docs", "adj") {
		t.Fatalf("custom AttachmentsDirectory = %q", cfg.AttachmentsDirectory)
	}
	if cfg.ResolvedAttachmentsURL() != "https://custom.example.com/upload" {
		t.Fatalf("custom AttachmentsURL = %q", cfg.ResolvedAttachmentsURL())
	}
}
