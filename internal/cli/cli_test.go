package cli

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"novuai-einvoice/internal/config"
	"novuai-einvoice/internal/processor"
	"novuai-einvoice/internal/store"
)

func testConfig(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{
  "execution": {"mode": "command", "process_existing_on_start": true},
  "watch_directory": "./in",
  "processed_directory": "./processed",
  "error_directory": "./error",
  "pdf_output_directory": "./pdf",
  "logs_directory": "./logs",
  "auth_url": "https://example.com/token",
  "policy": "policy",
  "client_id": "cid",
  "client_secret": "secret",
  "scope": "scope",
  "emission_base_url": "https://example.com/emit",
  "nit": 830052568
}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "in"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestDryRunValidatesXML(t *testing.T) {
	cfgPath := testConfig(t)
	in := filepath.Join(filepath.Dir(cfgPath), "in")
	if err := os.WriteFile(filepath.Join(in, "bueno.xml"), []byte("<Fe><x/></Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "process", "--all", "--dry-run"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "OK        bueno.xml") {
		t.Fatalf("salida = %s", out.String())
	}

	if err := os.WriteFile(filepath.Join(in, "roto.xml"), []byte("<Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if code := Run([]string{"--config", cfgPath, "process", "--all", "--dry-run"}, &out, &errb); code != ExitFailure {
		t.Fatalf("code = %d, se esperaba %d", code, ExitFailure)
	}
	if !strings.Contains(out.String(), "INVÁLIDO") {
		t.Fatalf("salida = %s", out.String())
	}
}

func TestUsageErrors(t *testing.T) {
	cfgPath := testConfig(t)
	cases := map[string][]string{
		"comando desconocido":        {"--config", cfgPath, "nada"},
		"process sin flags":          {"--config", cfgPath, "process"},
		"file y all juntos":          {"--config", cfgPath, "process", "--file", "a.xml", "--all"},
		"config inexistente":         {"--config", filepath.Join(t.TempDir(), "nope.json"), "process", "--all"},
		"modo inválido":              {"--config", cfgPath, "start", "--mode", "otro"},
		"interactive con argumentos": {"--config", cfgPath, "interactive", "extra"},
	}
	for name, args := range cases {
		var out, errb bytes.Buffer
		if code := Run(args, &out, &errb); code != ExitUsage {
			t.Errorf("%s: code = %d, se esperaba %d", name, code, ExitUsage)
		}
	}
}

func TestHelp(t *testing.T) {
	var out, errb bytes.Buffer
	if code := Run([]string{"help"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(out.String(), "process --all") {
		t.Fatalf("ayuda incompleta: %s", out.String())
	}
}

func TestSplitGlobal(t *testing.T) {
	cfg, rest, err := splitGlobal([]string{"process", "--config", "x.json", "--all"})
	if err != nil || cfg != "x.json" || strings.Join(rest, " ") != "process --all" {
		t.Fatalf("cfg=%q rest=%v err=%v", cfg, rest, err)
	}
	if _, _, err := splitGlobal([]string{"--config"}); err == nil {
		t.Fatal("se esperaba error sin valor")
	}
	if cfg, rest, _ := splitGlobal([]string{"--config=a.json", "start"}); cfg != "a.json" || len(rest) != 1 {
		t.Fatalf("forma --config= : cfg=%q rest=%v", cfg, rest)
	}
}

func TestExitFor(t *testing.T) {
	cases := []struct {
		name    string
		results []processor.Result
		want    int
	}{
		{"vacío", nil, ExitOK},
		{"todo ok", []processor.Result{{Status: processor.StatusProcessed}}, ExitOK},
		{"un fallo", []processor.Result{{Status: processor.StatusFailed}}, ExitFailure},
		{"fallo y ok", []processor.Result{{Status: processor.StatusProcessed}, {Status: processor.StatusFailed}}, ExitFailure},
		{"auth pesa más", []processor.Result{{Status: processor.StatusFailed, AuthFailure: true}, {Status: processor.StatusFailed}}, ExitAuth},
	}
	for _, c := range cases {
		if got := exitFor(c.results...); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestListCommand(t *testing.T) {
	cfgPath := testConfig(t)
	in := filepath.Join(filepath.Dir(cfgPath), "in")
	if err := os.WriteFile(filepath.Join(in, "fe-001.xml"), []byte("<Fe><Factura/></Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(in, "fe-002.xml"), []byte("<Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "list"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"fe-001.xml", "listo para enviar", "fe-002.xml", "XML inválido", "process --file fe-001.xml"} {
		if !strings.Contains(got, want) {
			t.Errorf("la salida no incluye %q:\n%s", want, got)
		}
	}

	out.Reset()
	if code := Run([]string{"--config", cfgPath, "list", "--names"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d", code)
	}
	if got := out.String(); got != "fe-001.xml\n" {
		t.Fatalf("--names = %q, se esperaba solo el archivo enviable", got)
	}
}

func TestListEmptyDirectory(t *testing.T) {
	cfgPath := testConfig(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "list"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(out.String(), "No hay XML") {
		t.Fatalf("salida = %s", out.String())
	}
	if code := Run([]string{"--config", cfgPath, "list", "--names"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d", code)
	}
}

func TestPDFPendingDownloadsAndReports(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte("%PDF-1.4 recuperado"))
	}))
	defer srv.Close()

	cfgPath := testConfig(t)
	base := filepath.Dir(cfgPath)
	ledgerPath := filepath.Join(base, "logs", "ledger.jsonl")
	if err := os.MkdirAll(filepath.Dir(ledgerPath), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := fmt.Sprintf(`{"sha256":"abc","state":"authorized","file":"fe-002.xml","id":"SETT100066","url_pdf":%q}`+"\n", srv.URL+"/doc.pdf")
	if err := os.WriteFile(ledgerPath, []byte(entry), 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "pdf", "--pending"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d, stderr = %s", code, errb.String())
	}
	target := filepath.Join(base, "pdf", "SETT100066_fe-002.pdf")
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("PDF no descargado: %v (salida=%s)", err, out.String())
	}
	if !strings.Contains(out.String(), "SETT100066") {
		t.Fatalf("salida = %s", out.String())
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("peticiones = %d", got)
	}

	// Segunda corrida: no hay nada pendiente.
	out.Reset()
	if code := Run([]string{"--config", cfgPath, "pdf", "--pending"}, &out, &errb); code != ExitOK {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(out.String(), "No hay PDFs pendientes") {
		t.Fatalf("salida = %s", out.String())
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("no debe volver a descargar, peticiones = %d", got)
	}
}

func TestPDFUsage(t *testing.T) {
	cfgPath := testConfig(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "pdf"}, &out, &errb); code != ExitUsage {
		t.Fatalf("sin flags: code = %d", code)
	}
	if code := Run([]string{"--config", cfgPath, "pdf", "--id", "NO-EXISTE"}, &out, &errb); code != ExitFailure {
		t.Fatalf("ID desconocido: code = %d", code)
	}
}

func TestInstallCreatesConfigDirsLedgerAndDB(t *testing.T) {
	base := t.TempDir()
	cfgPath := filepath.Join(base, "config.json")

	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "--install"}, &out, &errb); code != ExitOK {
		t.Fatalf("--install code = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "config.json creado") {
		t.Fatalf("salida inesperada:\n%s", out.String())
	}
	for _, p := range []string{
		cfgPath,
		filepath.Join(base, "in"),
		filepath.Join(base, "processed"),
		filepath.Join(base, "error"),
		filepath.Join(base, "pdf"),
		filepath.Join(base, "logs"),
		filepath.Join(base, "attachments"),
		filepath.Join(base, "logs", "ledger.jsonl"),
		filepath.Join(base, "logs", "einvoice.db"),
	} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("falta %s tras --install: %v", p, err)
		}
	}

	// Second run must keep existing config.json intact.
	custom := strings.Replace(out.String(), "config.json creado", "", 1)
	_ = custom
	origBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	modified := strings.Replace(string(origBytes), `"nit": 830052568`, `"nit": 900123456`, 1)
	if err := os.WriteFile(cfgPath, []byte(modified), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := Run([]string{"--config", cfgPath, "install"}, &out, &errb); code != ExitOK {
		t.Fatalf("segundo install code = %d, stderr = %s", code, errb.String())
	}
	if !strings.Contains(out.String(), "config.json existente") {
		t.Fatalf("debe conservar config.json existente:\n%s", out.String())
	}
	afterBytes, _ := os.ReadFile(cfgPath)
	if !strings.Contains(string(afterBytes), "900123456") {
		t.Fatal("install sobrescribió config.json existente")
	}
}

func TestProcessShortFlagsAndAttachmentsDryRun(t *testing.T) {
	cfgPath := testConfig(t)
	base := filepath.Dir(cfgPath)
	inDir := filepath.Join(base, "in")
	adjDir := filepath.Join(base, "attachments")
	_ = os.MkdirAll(inDir, 0o755)
	_ = os.MkdirAll(adjDir, 0o755)
	_ = os.WriteFile(filepath.Join(adjDir, "anexo1.pdf"), []byte("pdf1"), 0o644)
	_ = os.WriteFile(filepath.Join(inDir, "f1.xml"), []byte(`<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales></Fe>`), 0o644)

	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "process", "-f", "f1.xml", "-a", "anexo1.pdf", "--dry-run"}, &out, &errb); code != ExitOK {
		t.Fatalf("dry-run con -f y -a code=%d stderr=%s out=%s", code, errb.String(), out.String())
	}

	// -a con --all debe fallar con ExitUsage.
	out.Reset()
	errb.Reset()
	if code := Run([]string{"--config", cfgPath, "process", "--all", "-a", "anexo1.pdf"}, &out, &errb); code != ExitUsage {
		t.Fatalf("-a con --all code=%d, se esperaba %d", code, ExitUsage)
	}

	// -d sin -a debe fallar con ExitUsage.
	out.Reset()
	errb.Reset()
	if code := Run([]string{"--config", cfgPath, "process", "-f", "f1.xml", "-d"}, &out, &errb); code != ExitUsage {
		t.Fatalf("-d sin -a code=%d, se esperaba %d", code, ExitUsage)
	}
}

func TestProcessMissingFileIsLogged(t *testing.T) {
	cfgPath := testConfig(t)
	var out, errb bytes.Buffer
	if code := Run([]string{"--config", cfgPath, "process", "-f", "noexiste.xml"}, &out, &errb); code != ExitFailure {
		t.Fatalf("code = %d, se esperaba %d", code, ExitFailure)
	}
	if !strings.Contains(errb.String(), "archivo no encontrado") || !strings.Contains(errb.String(), "noexiste.xml") {
		t.Fatalf("stderr = %q", errb.String())
	}

	st, err := store.Open(filepath.Join(filepath.Dir(cfgPath), "logs", "einvoice.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM logs WHERE level = 'ERROR' AND message = 'archivo no encontrado' AND attrs_json LIKE '%noexiste.xml%'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("registros en logs = %d, err = %v", n, err)
	}
}

func TestInteractiveMissingFileIsLogged(t *testing.T) {
	cfg, err := config.Load(testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	var out, logs bytes.Buffer
	log := slog.New(newColorHandler(&logs, slog.LevelInfo))
	proc := processor.New(processor.Deps{Config: cfg, Log: log})

	code := runInteractive(context.Background(), cfg, proc, nil, strings.NewReader("noexiste.xml\nq\n"), &out, &out, log)
	if code != ExitOK {
		t.Fatalf("code = %d", code)
	}
	if !strings.Contains(logs.String(), "ERROR archivo no encontrado archivo=noexiste.xml") {
		t.Fatalf("log = %q", logs.String())
	}
}
