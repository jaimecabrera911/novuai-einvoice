// Package config loads and validates config.json (strict: unknown keys fail).
package config

import (
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Mode is the execution mode declared in execution.mode.
type Mode string

const (
	ModeWatcher Mode = "watcher"
	ModeCommand Mode = "command"
)

// Valid reports whether m is a supported execution mode.
func (m Mode) Valid() bool { return m == ModeWatcher || m == ModeCommand }

// Execution holds the trigger configuration.
type Execution struct {
	Mode                   Mode `json:"mode"`
	ProcessExistingOnStart bool `json:"process_existing_on_start"`
}

// Config is the fully validated application configuration.
type Config struct {
	Execution Execution `json:"execution"`

	WatchDirectory       string `json:"watch_directory"`
	ProcessedDirectory   string `json:"processed_directory"`
	ErrorDirectory       string `json:"error_directory"`
	PDFOutputDirectory   string `json:"pdf_output_directory"`
	LogsDirectory        string `json:"logs_directory"`
	AttachmentsDirectory string `json:"attachments_directory"`
	DatabasePath         string `json:"database_path"`

	AuthURL      string `json:"auth_url"`
	Policy       string `json:"policy"`
	SaaSTenantID string `json:"saas_tenant_id"`
	APIKey       string `json:"api_key"`
	GrantType    string `json:"grant_type"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	Scope        string `json:"scope"`

	EmissionBaseURL string `json:"emission_base_url"`
	AttachmentsURL  string `json:"attachments_url"`
	NIT             int64  `json:"nit"`
	Configuracion   string `json:"configuracion"`
	TimeoutSeconds  int    `json:"timeout_seconds"`
	MaxRetries      int    `json:"max_retries"`
	// PDFWaitSeconds es el presupuesto para esperar el PDF en S3. nil (clave
	// ausente) usa el default; 0 desactiva la espera (un solo intento).
	PDFWaitSeconds *int `json:"pdf_wait_seconds"`

	// Path is the absolute path of the file that was loaded.
	Path string `json:"-"`
	// Dir is the directory of the config file; relative paths resolve against it.
	Dir string `json:"-"`
}

// Environment variables that override config.json values.
const (
	EnvClientID     = "NOVU_CLIENT_ID"
	EnvClientSecret = "NOVU_CLIENT_SECRET"
	EnvAPIKey       = "NOVU_API_KEY"
	EnvSaaSTenantID = "NOVU_SAAS_TENANT_ID"
	EnvMode         = "NOVU_MODE"
	EnvConfigPath   = "NOVU_CONFIG"
)

const (
	defaultTimeoutSeconds = 30
	defaultMaxRetries     = 3
	defaultGrantType      = "client_credentials"
	defaultConfiguracion  = "default"
	defaultAttachmentsDir = "./attachments"
	minTimeoutSeconds     = 1
	maxTimeoutSeconds     = 300
	maxRetriesLimit       = 10
	defaultPDFWaitSeconds = 60
	maxPDFWaitSeconds     = 600
)

// Timeout is the per-request HTTP timeout.
func (c *Config) Timeout() time.Duration { return time.Duration(c.TimeoutSeconds) * time.Second }

// PDFWait is how long the downloader waits for the issuer to publish the PDF.
func (c *Config) PDFWait() time.Duration {
	if c.PDFWaitSeconds == nil {
		return defaultPDFWaitSeconds * time.Second
	}
	return time.Duration(*c.PDFWaitSeconds) * time.Second
}

// Directories returns the configured input/output directories in validation order.
func (c *Config) Directories() []string {
	return []string{
		c.WatchDirectory,
		c.ProcessedDirectory,
		c.ErrorDirectory,
		c.PDFOutputDirectory,
		c.LogsDirectory,
		c.AttachmentsDirectory,
	}
}

// ResolvedAttachmentsURL returns attachments_url if set, or derives it from
// emission_base_url by replacing /envieDocumento with /cargueAdjuntos.
func (c *Config) ResolvedAttachmentsURL() string {
	if strings.TrimSpace(c.AttachmentsURL) != "" {
		return strings.TrimSpace(c.AttachmentsURL)
	}
	u, err := url.Parse(c.EmissionBaseURL)
	if err != nil {
		return ""
	}
	if strings.HasSuffix(u.Path, "/envieDocumento") {
		u.Path = strings.TrimSuffix(u.Path, "/envieDocumento") + "/cargueAdjuntos"
	} else {
		u.Path = strings.TrimRight(u.Path, "/") + "/cargueAdjuntos"
	}
	return u.String()
}

// Load reads, decodes (strict), applies env overrides and defaults, validates
// and resolves relative paths against the config file directory.
func Load(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("no se indicó ruta de configuración")
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("ruta de configuración %q: %w", path, err)
	}
	f, err := os.Open(abs)
	if err != nil {
		return nil, fmt.Errorf("no se pudo abrir %q: %w", abs, err)
	}
	defer f.Close()

	cfg := &Config{}
	dec := json.NewDecoder(f)
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("config %q: %w", abs, err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("config %q: contenido extra después del objeto JSON", abs)
	}

	cfg.Path = abs
	cfg.Dir = filepath.Dir(abs)
	cfg.applyEnv()
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	cfg.resolvePaths()
	return cfg, nil
}

func (c *Config) applyEnv() {
	if v, ok := os.LookupEnv(EnvClientID); ok && v != "" {
		c.ClientID = v
	}
	if v, ok := os.LookupEnv(EnvClientSecret); ok && v != "" {
		c.ClientSecret = v
	}
	if v, ok := os.LookupEnv(EnvAPIKey); ok && v != "" {
		c.APIKey = v
	}
	if v, ok := os.LookupEnv(EnvSaaSTenantID); ok && v != "" {
		c.SaaSTenantID = v
	}
	if v, ok := os.LookupEnv(EnvMode); ok && v != "" {
		c.Execution.Mode = Mode(strings.TrimSpace(v))
	}
}

func (c *Config) applyDefaults() {
	if c.Execution.Mode == "" {
		// Avoid an accidental infinite watcher when the key is missing.
		c.Execution.Mode = ModeCommand
	}
	if c.GrantType == "" {
		c.GrantType = defaultGrantType
	}
	if c.Configuracion == "" {
		c.Configuracion = defaultConfiguracion
	}
	if c.TimeoutSeconds == 0 {
		c.TimeoutSeconds = defaultTimeoutSeconds
	}
	if c.MaxRetries == 0 {
		c.MaxRetries = defaultMaxRetries
	}
	if strings.TrimSpace(c.AttachmentsDirectory) == "" {
		c.AttachmentsDirectory = defaultAttachmentsDir
	}
}

// Validate reports every configuration problem at once.
func (c *Config) Validate() error {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if !c.Execution.Mode.Valid() {
		add("execution.mode debe ser %q o %q (actual: %q)", ModeWatcher, ModeCommand, c.Execution.Mode)
	}
	for name, value := range map[string]string{
		"watch_directory":      c.WatchDirectory,
		"processed_directory":  c.ProcessedDirectory,
		"error_directory":      c.ErrorDirectory,
		"pdf_output_directory": c.PDFOutputDirectory,
		"logs_directory":       c.LogsDirectory,
	} {
		if strings.TrimSpace(value) == "" {
			add("%s es obligatorio", name)
		}
	}
	if err := checkURL(c.AuthURL); err != nil {
		add("auth_url: %v", err)
	}
	if strings.TrimSpace(c.Policy) == "" {
		add("policy es obligatorio")
	}
	if strings.TrimSpace(c.ClientID) == "" {
		add("client_id es obligatorio (o %s)", EnvClientID)
	}
	if strings.TrimSpace(c.ClientSecret) == "" {
		add("client_secret es obligatorio (o %s)", EnvClientSecret)
	}
	if strings.TrimSpace(c.Scope) == "" {
		add("scope es obligatorio")
	}
	if c.GrantType != defaultGrantType {
		add("grant_type debe ser %q (actual: %q)", defaultGrantType, c.GrantType)
	}
	if err := checkURL(c.EmissionBaseURL); err != nil {
		add("emission_base_url: %v", err)
	}
	if strings.TrimSpace(c.AttachmentsURL) != "" {
		if err := checkURL(c.AttachmentsURL); err != nil {
			add("attachments_url: %v", err)
		}
	}
	if c.NIT <= 0 {
		add("nit debe ser un entero positivo (actual: %d)", c.NIT)
	}
	if c.TimeoutSeconds < minTimeoutSeconds || c.TimeoutSeconds > maxTimeoutSeconds {
		add("timeout_seconds debe estar entre %d y %d (actual: %d)", minTimeoutSeconds, maxTimeoutSeconds, c.TimeoutSeconds)
	}
	if c.MaxRetries < 0 || c.MaxRetries > maxRetriesLimit {
		add("max_retries debe estar entre 0 y %d (actual: %d)", maxRetriesLimit, c.MaxRetries)
	}
	if strings.TrimSpace(c.Configuracion) == "" {
		add("configuracion es obligatorio")
	}
	if c.PDFWaitSeconds != nil && (*c.PDFWaitSeconds < 0 || *c.PDFWaitSeconds > maxPDFWaitSeconds) {
		add("pdf_wait_seconds debe estar entre 0 y %d (actual: %d)", maxPDFWaitSeconds, *c.PDFWaitSeconds)
	}
	if len(problems) > 0 {
		return fmt.Errorf("configuración inválida:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

func checkURL(raw string) error {
	if strings.TrimSpace(raw) == "" {
		return fmt.Errorf("es obligatorio")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%q no es una URL válida: %w", raw, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return fmt.Errorf("%q debe usar http o https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%q no tiene host", raw)
	}
	return nil
}

func (c *Config) resolvePaths() {
	resolve := func(p string) string {
		if filepath.IsAbs(p) {
			return filepath.Clean(p)
		}
		return filepath.Join(c.Dir, p)
	}
	c.WatchDirectory = resolve(c.WatchDirectory)
	c.ProcessedDirectory = resolve(c.ProcessedDirectory)
	c.ErrorDirectory = resolve(c.ErrorDirectory)
	c.PDFOutputDirectory = resolve(c.PDFOutputDirectory)
	c.LogsDirectory = resolve(c.LogsDirectory)
	c.AttachmentsDirectory = resolve(c.AttachmentsDirectory)
	if strings.TrimSpace(c.DatabasePath) == "" {
		c.DatabasePath = filepath.Join(c.LogsDirectory, "einvoice.db")
	} else {
		c.DatabasePath = resolve(c.DatabasePath)
	}
}
