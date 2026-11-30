package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"novuai-einvoice/internal/processor"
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
