package processor_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"novuai-einvoice/internal/api"
	"novuai-einvoice/internal/auth"
	"novuai-einvoice/internal/config"
	"novuai-einvoice/internal/ledger"
	"novuai-einvoice/internal/processor"
	"novuai-einvoice/internal/store"
)

const feXML = `<Fe><Factura><ID>SETT100065</ID></Factura></Fe>`

type env struct {
	cfg  *config.Config
	proc *processor.Processor
	led  *ledger.Ledger
	st   *store.Store
	emit *atomic.Int32
	dirs map[string]string
}

type opts struct {
	emit     http.HandlerFunc
	pdf      http.HandlerFunc
	timeout  time.Duration
	progress func(string, processor.Step)
}

func newEnv(t *testing.T, o opts) *env {
	t.Helper()
	base := t.TempDir()
	dirs := map[string]string{}
	for _, name := range []string{"in", "processed", "error", "pdf", "logs"} {
		dirs[name] = filepath.Join(base, name)
		if err := os.MkdirAll(dirs[name], 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if o.timeout == 0 {
		o.timeout = 3 * time.Second
	}
	emits := &atomic.Int32{}
	if o.emit == nil {
		o.emit = func(w http.ResponseWriter, r *http.Request) {
			emits.Add(1)
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"trackId":       "trk",
				"statusMessage": "autorizada",
				"id":            "SETT100065",
				"cufe":          "cufe-abc",
				"urlPdf":        "http://" + r.Host + "/pdf",
				"succeeded":     true,
				"messages":      []any{},
			})
		}
	}
	if o.pdf == nil {
		o.pdf = func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("%PDF-1.4 fake")) }
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/emit", o.emit)
	mux.HandleFunc("/pdf", o.pdf)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cfg := &config.Config{
		Execution:          config.Execution{Mode: config.ModeCommand},
		WatchDirectory:     dirs["in"],
		ProcessedDirectory: dirs["processed"],
		ErrorDirectory:     dirs["error"],
		PDFOutputDirectory: dirs["pdf"],
		LogsDirectory:      dirs["logs"],
		AuthURL:            srv.URL + "/token",
		Policy:             "policy",
		ClientID:           "cid",
		ClientSecret:       "secret",
		Scope:              "scope",
		EmissionBaseURL:    srv.URL + "/emit",
		NIT:                830052568,
		Configuracion:      "default",
		TimeoutSeconds:     int(o.timeout.Seconds()),
		MaxRetries:         0,
	}
	tokens := auth.New(auth.Config{
		AuthURL: cfg.AuthURL, Policy: cfg.Policy, ClientID: cfg.ClientID,
		ClientSecret: cfg.ClientSecret, Scope: cfg.Scope,
	}, &http.Client{Timeout: o.timeout}, nil)
	client := api.New(api.Config{
		BaseURL: cfg.EmissionBaseURL, NIT: cfg.NIT, Configuracion: cfg.Configuracion,
		MaxRetries: cfg.MaxRetries, Timeout: o.timeout,
	}, tokens)
	led, err := ledger.Open(filepath.Join(dirs["logs"], "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = led.Close() })
	st, err := store.Open(filepath.Join(dirs["logs"], "einvoice.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	proc := processor.New(processor.Deps{
		Config: cfg, Client: client, Ledger: led, Store: st,
		Log:              slog.New(slog.NewTextHandler(io.Discard, nil)),
		Stability:        5 * time.Millisecond,
		StabilityTimeout: 2 * time.Second,
		Progress:         o.progress,
	})
	return &env{cfg: cfg, proc: proc, led: led, st: st, emit: emits, dirs: dirs}
}

func (e *env) write(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(e.dirs["in"], name)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestProcessSuccessThenLedgerReplay(t *testing.T) {
	e := newEnv(t, opts{})
	path := e.write(t, "factura01.xml", feXML)

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusProcessed {
		t.Fatalf("status = %q (%s)", res.Status, res.Detail)
	}
	if res.ID != "SETT100065" || res.CUFE != "cufe-abc" {
		t.Fatalf("identificadores = %+v", res)
	}
	if res.StatusMessage != "autorizada" {
		t.Fatalf("statusMessage del 200 = %q, se esperaba que se propagara", res.StatusMessage)
	}
	if !exists(filepath.Join(e.dirs["pdf"], "SETT100065_factura01.pdf")) {
		t.Fatalf("PDF no guardado; warnings=%v", res.Warnings)
	}
	if !exists(filepath.Join(e.dirs["processed"], "factura01.xml")) {
		t.Fatal("XML no movido a processed")
	}
	if exists(path) {
		t.Fatal("el XML sigue en watch_directory")
	}
	if !exists(filepath.Join(e.dirs["logs"], "SETT100065_response.json")) {
		t.Fatal("response JSON no guardado")
	}
	if got := e.emit.Load(); got != 1 {
		t.Fatalf("emisiones = %d, se esperaba 1", got)
	}

	// El XML reaparece (move fallido o ERP que vuelve a dejarlo): el ledger
	// debe evitar el segundo POST.
	again := e.write(t, "factura01.xml", feXML)
	res2 := e.proc.Process(context.Background(), again)
	if res2.Status != processor.StatusProcessed {
		t.Fatalf("replay status = %q", res2.Status)
	}
	if !strings.Contains(res2.Detail, "ledger") {
		t.Fatalf("detalle = %q, se esperaba mención al ledger", res2.Detail)
	}
	if res2.StatusMessage != "autorizada" {
		t.Fatalf("el replay debe conservar el statusMessage del ledger, se obtuvo %q", res2.StatusMessage)
	}
	if got := e.emit.Load(); got != 1 {
		t.Fatalf("emisiones tras replay = %d, se esperaba 1 (no reenviar)", got)
	}
	if !exists(filepath.Join(e.dirs["processed"], "factura01_2.xml")) {
		t.Fatal("el replay debía mover el XML a processed")
	}
	// El replay no debe duplicar el comprobante ya descargado.
	entries, err := os.ReadDir(e.dirs["pdf"])
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		names := make([]string, 0, len(entries))
		for _, en := range entries {
			names = append(names, en.Name())
		}
		t.Fatalf("el replay duplicó el PDF: %v", names)
	}
}

func TestProcessReportsStepsInOrder(t *testing.T) {
	var steps []processor.Step
	e := newEnv(t, opts{progress: func(file string, s processor.Step) {
		if file != "factura01.xml" {
			t.Errorf("paso %q reportado para %q", s, file)
		}
		steps = append(steps, s)
	}})
	join := func(ss []processor.Step) string {
		out := make([]string, len(ss))
		for i, s := range ss {
			out[i] = string(s)
		}
		return strings.Join(out, ",")
	}

	e.proc.Process(context.Background(), e.write(t, "factura01.xml", feXML))
	if got, want := join(steps), "check,validate,send,record,pdf,archive,done"; got != want {
		t.Fatalf("pasos = %s, se esperaba %s", got, want)
	}

	steps = nil
	e.proc.Process(context.Background(), e.write(t, "factura01.xml", feXML))
	if got, want := join(steps), "check,validate,replay,pdf,archive,done"; got != want {
		t.Fatalf("pasos del replay = %s, se esperaba %s", got, want)
	}

	steps = nil
	e.proc.Process(context.Background(), e.write(t, "factura01.xml", "<Fe><roto"))
	if got, want := join(steps), "check,validate,archive,done"; got != want {
		t.Fatalf("pasos del XML inválido = %s, se esperaba %s", got, want)
	}
}

func TestProcessMissingAttachmentIsLoggedAndKeepsXML(t *testing.T) {
	e := newEnv(t, opts{})
	e.cfg.AttachmentsDirectory = t.TempDir()
	path := e.write(t, "factura01.xml", `<Fe><Adicionales><IncluirAdjuntos>true</IncluirAdjuntos></Adicionales></Fe>`)

	res := e.proc.ProcessWithAttachments(context.Background(), path, []string{"noexiste.pdf"})
	if res.Status != processor.StatusFailed || !res.Left {
		t.Fatalf("se esperaba fallo con el XML en espera: %+v", res)
	}
	if !exists(path) {
		t.Fatal("el XML debe quedarse en watch_directory")
	}
	if got := e.emit.Load(); got != 0 {
		t.Fatalf("emisiones = %d, no debía enviarse nada", got)
	}
	var msg string
	if err := e.st.DB().QueryRow(`SELECT message FROM errors WHERE error_kind = 'attachments' AND file_name = 'factura01.xml'`).Scan(&msg); err != nil {
		t.Fatalf("falta el error de adjuntos en SQLite: %v", err)
	}
	if !strings.Contains(msg, "noexiste.pdf") {
		t.Fatalf("el mensaje debe nombrar el adjunto: %q", msg)
	}
}

func TestProcessRejectedGoesToErrorDir(t *testing.T) {
	e := newEnv(t, opts{emit: func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"reasonMessage":"NIT no autorizado","statusMessage":"rechazada","messages":[{"code":"FAB01"}]}`))
	}})
	path := e.write(t, "factura02.xml", feXML)

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusFailed {
		t.Fatalf("status = %q", res.Status)
	}
	if !strings.Contains(res.Detail, "NIT no autorizado") {
		t.Fatalf("detalle = %q", res.Detail)
	}
	if !exists(filepath.Join(e.dirs["error"], "factura02.xml")) {
		t.Fatal("XML no movido a error")
	}
	artifact := filepath.Join(e.dirs["logs"], "factura02_error.json")
	if !exists(artifact) {
		t.Fatal("artefacto _error.json no escrito")
	}
	data, _ := os.ReadFile(artifact)
	if !strings.Contains(string(data), "rejected") {
		t.Fatalf("artefacto = %s", data)
	}
}

func TestProcessAmbiguousQuarantinesWithoutResend(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{
		timeout: 150 * time.Millisecond,
		emit: func(w http.ResponseWriter, _ *http.Request) {
			calls.Add(1)
			time.Sleep(400 * time.Millisecond)
			_, _ = w.Write([]byte(`{"succeeded":true,"id":"SETT1"}`))
		},
	})
	path := e.write(t, "factura03.xml", feXML)

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusFailed {
		t.Fatalf("status = %q", res.Status)
	}
	if !strings.Contains(res.Detail, "desconocido") {
		t.Fatalf("detalle = %q", res.Detail)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("peticiones = %d, se esperaba 1 (cuarentena, sin reintento)", got)
	}
	if !exists(filepath.Join(e.dirs["error"], "factura03.xml")) {
		t.Fatal("XML no movido a error")
	}
	if !exists(filepath.Join(e.dirs["logs"], "factura03_ambiguous.json")) {
		t.Fatal("artefacto _ambiguous.json no escrito")
	}
}

func TestProcessMalformedXMLNeverCallsAPI(t *testing.T) {
	e := newEnv(t, opts{})
	path := e.write(t, "roto.xml", "<Fe><Factura>")

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusFailed {
		t.Fatalf("status = %q", res.Status)
	}
	if !strings.Contains(strings.ToLower(res.Detail), "xml") {
		t.Fatalf("detalle = %q", res.Detail)
	}
	if got := e.emit.Load(); got != 0 {
		t.Fatalf("emisiones = %d, se esperaba 0", got)
	}
	if !exists(filepath.Join(e.dirs["error"], "roto.xml")) {
		t.Fatal("XML no movido a error")
	}
	artifact := filepath.Join(e.dirs["logs"], "roto_error.json")
	data, err := os.ReadFile(artifact)
	if err != nil {
		t.Fatalf("artefacto: %v", err)
	}
	if !strings.Contains(string(data), "malformed_xml") {
		t.Fatalf("artefacto = %s", data)
	}
}

func TestProcessPDFFailureStillMovesToProcessed(t *testing.T) {
	e := newEnv(t, opts{pdf: func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}})
	path := e.write(t, "factura04.xml", feXML)

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusProcessed {
		t.Fatalf("status = %q (%s)", res.Status, res.Detail)
	}
	if !exists(filepath.Join(e.dirs["processed"], "factura04.xml")) {
		t.Fatal("una factura autorizada debe moverse a processed aunque falle el PDF")
	}
	joined := strings.Join(res.Warnings, " | ")
	if !strings.Contains(joined, "PDF no descargado") || !strings.Contains(joined, "/pdf") {
		t.Fatalf("advertencia crítica ausente: %v", res.Warnings)
	}
}

func TestProcessAll(t *testing.T) {
	e := newEnv(t, opts{})
	e.write(t, "a.xml", feXML)
	e.write(t, "b.xml", `<Fe><Factura><ID>SETT100066</ID></Factura></Fe>`)
	e.write(t, "nota.txt", "ignorar")

	results := e.proc.ProcessAll(context.Background())
	if len(results) != 2 {
		t.Fatalf("resultados = %d, se esperaba 2", len(results))
	}
	for _, r := range results {
		if r.Status != processor.StatusProcessed {
			t.Fatalf("%s: %q (%s)", r.File, r.Status, r.Detail)
		}
	}
	entries, _ := os.ReadDir(e.dirs["processed"])
	if len(entries) != 2 {
		t.Fatalf("processed = %d archivos", len(entries))
	}
}

func TestResolveFile(t *testing.T) {
	e := newEnv(t, opts{})
	path := e.write(t, "factura05.xml", feXML)

	got, err := e.proc.ResolveFile("factura05.xml")
	if err != nil || got != path {
		t.Fatalf("ResolveFile = %q, %v", got, err)
	}
	if _, err := e.proc.ResolveFile("no-existe.xml"); err == nil {
		t.Fatal("se esperaba error para un archivo inexistente")
	}
}

func TestParseFe(t *testing.T) {
	cases := []struct {
		name string
		body string
		ok   bool
	}{
		{"válido", feXML, true},
		{"minúsculas", `<fe><x/></fe>`, true},
		{"raíz incorrecta", `<Factura/>`, false},
		{"truncado", `<Fe><Factura>`, false},
		{"vacío", ``, false},
		{"sin raíz", `<?xml version="1.0"?>`, false},
	}
	for _, c := range cases {
		err := processor.ParseFe([]byte(c.body))
		if c.ok && err != nil {
			t.Errorf("%s: error inesperado %v", c.name, err)
		}
		if !c.ok && err == nil {
			t.Errorf("%s: se esperaba error", c.name)
		}
	}
}

func TestProcessRejectedTokenIsAuthFailureAndKeepsFile(t *testing.T) {
	var calls atomic.Int32
	e := newEnv(t, opts{emit: func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Unauthorized"}`))
	}})
	path := e.write(t, "factura06.xml", feXML)

	res := e.proc.Process(context.Background(), path)
	if res.Status != processor.StatusFailed {
		t.Fatalf("status = %q", res.Status)
	}
	if !res.AuthFailure {
		t.Fatalf("AuthFailure = false; un 401 persistente debe salir con código 3")
	}
	if !res.Left {
		t.Fatal("el archivo debe quedarse en watch_directory")
	}
	if !exists(path) {
		t.Fatal("el XML no debe moverse a error por un fallo de autenticación")
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2 (401 → renovar token → reintentar)", got)
	}
}

func TestCandidatesClassifiesWithoutSideEffects(t *testing.T) {
	e := newEnv(t, opts{})
	e.write(t, "fe-001.xml", feXML)
	e.write(t, "fe-002.xml", "<Fe><Factura>")
	e.write(t, "fe-003.xml", "")
	e.write(t, "nota.txt", "ignorar")

	// fe-004 se envía y luego reaparece: el ledger debe marcarlo autorizado.
	path := e.write(t, "fe-004.xml", `<Fe><Factura><ID>DUP</ID></Factura></Fe>`)
	if res := e.proc.Process(context.Background(), path); res.Status != processor.StatusProcessed {
		t.Fatalf("preparación: %q (%s)", res.Status, res.Detail)
	}
	e.write(t, "fe-004.xml", `<Fe><Factura><ID>DUP</ID></Factura></Fe>`)

	candidates, err := e.proc.Candidates()
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	states := map[string]processor.CandidateState{}
	for _, c := range candidates {
		states[c.File] = c.State
	}
	if len(candidates) != 4 {
		t.Fatalf("candidatos = %d (%v), se esperaban 4", len(candidates), states)
	}
	if _, ok := states["nota.txt"]; ok {
		t.Fatal("los archivos que no son .xml no son candidatos")
	}
	want := map[string]processor.CandidateState{
		"fe-001.xml": processor.CandidateReady,
		"fe-002.xml": processor.CandidateInvalid,
		"fe-003.xml": processor.CandidateEmpty,
		"fe-004.xml": processor.CandidateAuthorized,
	}
	for file, state := range want {
		if states[file] != state {
			t.Errorf("%s: estado = %q, se esperaba %q", file, states[file], state)
		}
	}
	if !processor.CandidateReady.Sendable() || processor.CandidateAuthorized.Sendable() {
		t.Fatal("Sendable mal definido")
	}

	// Listar no mueve ni reenvía nada.
	if got := e.emit.Load(); got != 1 {
		t.Fatalf("emisiones = %d, listar no debe enviar", got)
	}
	if !exists(filepath.Join(e.dirs["in"], "fe-001.xml")) {
		t.Fatal("listar no debe mover archivos")
	}
}

func TestCandidatesMarksRejectedFromLedger(t *testing.T) {
	e := newEnv(t, opts{emit: func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"reasonMessage":"NIT no autorizado"}`))
	}})
	body := `<Fe><Factura><ID>R1</ID></Factura></Fe>`
	path := e.write(t, "rechazada.xml", body)
	if res := e.proc.Process(context.Background(), path); res.Status != processor.StatusFailed {
		t.Fatalf("preparación: %q", res.Status)
	}
	// El ERP vuelve a dejar el mismo contenido: el ledger lo marca rechazado.
	e.write(t, "rechazada.xml", body)

	candidates, err := e.proc.Candidates()
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	if len(candidates) != 1 {
		t.Fatalf("candidatos = %d", len(candidates))
	}
	if candidates[0].State != processor.CandidateRejected {
		t.Fatalf("estado = %q, se esperaba rejected (%s)", candidates[0].State, candidates[0].Note)
	}
	if candidates[0].State.Sendable() {
		t.Fatal("un contenido ya rechazado no debe marcarse enviable")
	}
}

func TestExampleXMLIsWellFormed(t *testing.T) {
	// El ejemplo versionado debe seguir sirviendo para `--dry-run`: si alguien
	// lo edita y lo rompe, esto falla antes de publicarlo.
	data, err := os.ReadFile(filepath.Join("..", "..", "examples", "fe-example.xml"))
	if err != nil {
		t.Fatalf("no se pudo leer examples/fe-example.xml: %v", err)
	}
	if err := processor.ParseFe(data); err != nil {
		t.Fatalf("examples/fe-example.xml no es válido: %v", err)
	}
	for _, leaked := range []string{"830052568", "800221079", "ARIES", "TODO HIERROS", "24101580962"} {
		if bytes.Contains(data, []byte(leaked)) {
			t.Fatalf("el ejemplo contiene el dato real %q", leaked)
		}
	}
}

func TestPendingPDFsAndFetch(t *testing.T) {
	e := newEnv(t, opts{})
	body := `<Fe><Factura><ID>SETT200001</ID></Factura></Fe>`
	path := e.write(t, "fe-010.xml", body)

	if res := e.proc.Process(context.Background(), path); res.Status != processor.StatusProcessed {
		t.Fatalf("preparación: %q (%s)", res.Status, res.Detail)
	}
	pdf := filepath.Join(e.dirs["pdf"], "SETT100065_fe-010.pdf")
	if err := os.Remove(pdf); err != nil {
		t.Fatalf("no se pudo simular la ausencia del PDF: %v", err)
	}

	pending := e.proc.PendingPDFs()
	if len(pending) != 1 {
		t.Fatalf("pendientes = %d, se esperaba 1", len(pending))
	}
	item := pending[0]
	if item.Present {
		t.Fatal("debe figurar como ausente")
	}
	if item.Expired {
		t.Fatal("la URL de pruebas no lleva Expires")
	}
	if item.Target != pdf {
		t.Fatalf("target = %q, se esperaba %q", item.Target, pdf)
	}

	got, err := e.proc.FetchPDF(context.Background(), item)
	if err != nil {
		t.Fatalf("FetchPDF: %v", err)
	}
	if !exists(got) || got != pdf {
		t.Fatalf("archivo = %q", got)
	}

	// Segunda vez: no vuelve a descargar.
	if _, err := e.proc.FetchPDF(context.Background(), item); err != nil {
		t.Fatalf("FetchPDF idempotente: %v", err)
	}
	if n := len(e.proc.PendingPDFs()); n != 1 || !e.proc.PendingPDFs()[0].Present {
		t.Fatalf("tras descargar debe figurar presente (n=%d)", n)
	}
}

func TestPendingPDFsSkipsExpiredLinks(t *testing.T) {
	e := newEnv(t, opts{})
	// Entrada autorizada cuyo url_pdf ya expiró.
	expired := "https://s3.amazonaws.com/bucket/doc.pdf?Expires=1000&Signature=x"
	if err := e.led.Append(ledger.Entry{
		SHA256: "deadbeef", State: ledger.StateAuthorized, File: "fe-020.xml",
		ID: "SETT300001", URLPDF: expired,
	}); err != nil {
		t.Fatal(err)
	}

	pending := e.proc.PendingPDFs()
	if len(pending) != 1 {
		t.Fatalf("pendientes = %d", len(pending))
	}
	if !pending[0].Expired {
		t.Fatal("debe detectar la firma caducada")
	}
	if _, err := e.proc.FetchPDF(context.Background(), pending[0]); err == nil {
		t.Fatal("no debe intentar descargar una URL caducada")
	}
}

func TestProcessorPersistsToSQLite(t *testing.T) {
	var mode atomic.Int32 // 0: 503 retryable, 1: 200 ok, 2: 200 business reject
	e := newEnv(t, opts{
		emit: func(w http.ResponseWriter, r *http.Request) {
			switch mode.Load() {
			case 0:
				w.WriteHeader(http.StatusServiceUnavailable)
			case 1:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"trackId": "t1", "statusMessage": "autorizada", "id": "SETT100065",
					"cufe": "cufe1", "urlPdf": "http://" + r.Host + "/pdf", "succeeded": true, "messages": []any{},
				})
			case 2:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"succeeded": false, "reason": "NIT inválido", "messages": []any{nil},
				})
			}
		},
	})

	// 1) Retryable 503 -> pendiente
	f1 := e.write(t, "f1.xml", feXML)
	if r := e.proc.Process(context.Background(), f1); !r.Left {
		t.Fatalf("expected Left=true on 503, got %+v", r)
	}
	var st1 string
	if err := e.st.DB().QueryRow(`SELECT status FROM invoices WHERE file_name = 'f1.xml'`).Scan(&st1); err != nil || st1 != string(store.StatusPendiente) {
		t.Fatalf("f1 status = %q, err=%v", st1, err)
	}

	// 2) Same file succeeds on next attempt -> enviado with pdf_downloaded=1 and attempts=2
	mode.Store(1)
	if r := e.proc.Process(context.Background(), f1); r.Status != processor.StatusProcessed {
		t.Fatalf("expected StatusProcessed, got %+v", r)
	}
	var attempts, pdfDL int
	if err := e.st.DB().QueryRow(`SELECT status, attempts, pdf_downloaded FROM invoices WHERE file_name = 'f1.xml'`).Scan(&st1, &attempts, &pdfDL); err != nil {
		t.Fatal(err)
	}
	if st1 != string(store.StatusEnviado) || attempts != 2 || pdfDL != 1 {
		t.Fatalf("f1 after success: status=%q attempts=%d pdf_downloaded=%d", st1, attempts, pdfDL)
	}

	// 3) Business rejection -> fallo_definitivo + row in errors
	mode.Store(2)
	f2 := e.write(t, "f2.xml", `<Fe><Factura><ID>SETT100066</ID></Factura></Fe>`)
	e.proc.Process(context.Background(), f2)
	var st2, sub2 string
	if err := e.st.DB().QueryRow(`SELECT status, substatus FROM invoices WHERE file_name = 'f2.xml'`).Scan(&st2, &sub2); err != nil {
		t.Fatal(err)
	}
	if st2 != string(store.StatusFalloDefinitivo) || sub2 != "rejected" {
		t.Fatalf("f2 status=%q sub=%q", st2, sub2)
	}
	var errCount int
	_ = e.st.DB().QueryRow(`SELECT COUNT(*) FROM errors WHERE error_kind = 'business' AND file_name = 'f2.xml'`).Scan(&errCount)
	if errCount != 1 {
		t.Fatalf("expected 1 business error row, got %d", errCount)
	}
}

func TestHasIncludeAttachments(t *testing.T) {
	cases := []struct {
		name string
		xml  string
		want bool
	}{
		{"True capitalized", `<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales></Fe>`, true},
		{"true lowercase", `<Fe><Adicionales><IncluirAdjuntos> true </IncluirAdjuntos></Adicionales></Fe>`, true},
		{"false", `<Fe><Adicionales><IncluirAdjuntos>false</IncluirAdjuntos></Adicionales></Fe>`, false},
		{"missing", `<Fe><Factura><ID>1</ID></Factura></Fe>`, false},
	}
	for _, tc := range cases {
		got, err := processor.HasIncludeAttachments([]byte(tc.xml))
		if err != nil {
			t.Fatalf("%s: err=%v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestProcessWithAttachmentsValidationAndZipUpload(t *testing.T) {
	base := t.TempDir()
	adjDir := filepath.Join(base, "adjuntos")
	if err := os.MkdirAll(adjDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adjDir, "a.txt"), []byte("contenido-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(adjDir, "b.txt"), []byte("contenido-b"), 0o644); err != nil {
		t.Fatal(err)
	}

	var emitCalls, attachCalls atomic.Int32
	var gotTrackID, gotFileName string
	var gotFileBytes []byte

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/emit", func(w http.ResponseWriter, _ *http.Request) {
		emitCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"succeeded":true,"id":"SETT100017","trackId":"trk-999","cufe":"c1","statusMessage":"OK"}`))
	})
	mux.HandleFunc("/cargueAdjuntos", func(w http.ResponseWriter, r *http.Request) {
		attachCalls.Add(1)
		if err := r.ParseMultipartForm(4 << 20); err != nil {
			t.Fatalf("ParseMultipartForm: %v", err)
		}
		gotTrackID = r.FormValue("trackId")
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("FormFile: %v", err)
		}
		defer f.Close()
		gotFileName = hdr.Filename
		gotFileBytes, _ = io.ReadAll(f)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"succeeded":true,"statusMessage":"Adjunto recibido"}`))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dirs := map[string]string{
		"in":        filepath.Join(base, "in"),
		"processed": filepath.Join(base, "processed"),
		"error":     filepath.Join(base, "error"),
		"pdf":       filepath.Join(base, "pdf"),
		"logs":      filepath.Join(base, "logs"),
	}
	for _, d := range dirs {
		_ = os.MkdirAll(d, 0o755)
	}
	cfg := &config.Config{
		Execution:            config.Execution{Mode: config.ModeCommand},
		WatchDirectory:       dirs["in"],
		ProcessedDirectory:   dirs["processed"],
		ErrorDirectory:       dirs["error"],
		PDFOutputDirectory:   dirs["pdf"],
		LogsDirectory:        dirs["logs"],
		AttachmentsDirectory: adjDir,
		AuthURL:              srv.URL + "/token",
		Policy:               "p",
		ClientID:             "cid",
		ClientSecret:         "sec",
		Scope:                "sc",
		EmissionBaseURL:      srv.URL + "/emit",
		AttachmentsURL:       srv.URL + "/cargueAdjuntos",
		NIT:                  830052568,
		Configuracion:        "default",
		TimeoutSeconds:       5,
	}
	tokens := auth.New(auth.Config{
		AuthURL: cfg.AuthURL, Policy: cfg.Policy, ClientID: cfg.ClientID,
		ClientSecret: cfg.ClientSecret, Scope: cfg.Scope,
	}, &http.Client{Timeout: 5 * time.Second}, nil)
	client := api.New(api.Config{
		BaseURL: cfg.EmissionBaseURL, AttachmentsURL: cfg.AttachmentsURL,
		NIT: cfg.NIT, Configuracion: cfg.Configuracion, Timeout: 5 * time.Second,
	}, tokens)
	led, err := ledger.Open(filepath.Join(dirs["logs"], "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer led.Close()
	proc := processor.New(processor.Deps{
		Config: cfg, Client: client, Ledger: led,
		Stability: 5 * time.Millisecond, StabilityTimeout: time.Second,
	})

	// 1) Sin <IncluirAdjuntos>True</IncluirAdjuntos> -> falla antes de llamar a Emit.
	noFlagXML := filepath.Join(dirs["in"], "noflag.xml")
	_ = os.WriteFile(noFlagXML, []byte(`<Fe><Factura><ID>1</ID></Factura></Fe>`), 0o644)
	r1 := proc.ProcessWithAttachments(context.Background(), noFlagXML, []string{"a.txt"})
	if r1.Status != processor.StatusFailed || !r1.Left || emitCalls.Load() != 0 {
		t.Fatalf("se esperaba fallo previo sin emitir: %+v emitCalls=%d", r1, emitCalls.Load())
	}

	// 2) Adjunto inexistente -> falla antes de llamar a Emit.
	okXML := filepath.Join(dirs["in"], "factura.xml")
	_ = os.WriteFile(okXML, []byte(`<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales></Fe>`), 0o644)
	r2 := proc.ProcessWithAttachments(context.Background(), okXML, []string{"no-existe.pdf"})
	if r2.Status != processor.StatusFailed || !r2.Left || emitCalls.Load() != 0 {
		t.Fatalf("se esperaba fallo por adjunto faltante sin emitir: %+v emitCalls=%d", r2, emitCalls.Load())
	}

	// 3) Flujo exitoso con 2 archivos -> emite, comprime en ZIP y envía con trackId.
	r3 := proc.ProcessWithAttachments(context.Background(), okXML, []string{"a.txt", "b.txt"})
	if r3.Status != processor.StatusProcessed || !r3.AttachmentsUploaded {
		t.Fatalf("flujo con adjuntos falló: %+v", r3)
	}
	if emitCalls.Load() != 1 || attachCalls.Load() != 1 || gotTrackID != "trk-999" || gotFileName != "SETT100017_adjuntos.zip" {
		t.Fatalf("emit=%d attach=%d trackId=%q file=%q", emitCalls.Load(), attachCalls.Load(), gotTrackID, gotFileName)
	}
	zr, err := zip.NewReader(bytes.NewReader(gotFileBytes), int64(len(gotFileBytes)))
	if err != nil {
		t.Fatalf("zip inválido: %v", err)
	}
	if len(zr.File) != 2 || zr.File[0].Name != "a.txt" || zr.File[1].Name != "b.txt" {
		t.Fatalf("entradas zip inesperadas: %+v", zr.File)
	}

	// 4) Flujo exitoso con 1 solo archivo -> envía tal cual sin comprimir (via replay).
	okXML2 := filepath.Join(dirs["in"], "factura_single.xml")
	_ = os.WriteFile(okXML2, []byte(`<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales></Fe>`), 0o644)
	r4 := proc.ProcessWithAttachments(context.Background(), okXML2, []string{"a.txt"})
	if r4.Status != processor.StatusProcessed || !r4.AttachmentsUploaded {
		t.Fatalf("flujo con 1 adjunto falló: %+v", r4)
	}
	if gotFileName != "a.txt" || string(gotFileBytes) != "contenido-a" {
		t.Fatalf("con 1 archivo debe enviarse tal cual: file=%q bytes=%q", gotFileName, gotFileBytes)
	}
}

func TestDeleteAttachmentsOnlyOnSuccess(t *testing.T) {
	base := t.TempDir()
	adjDir := filepath.Join(base, "adjuntos")
	dirs := map[string]string{
		"in":        filepath.Join(base, "in"),
		"processed": filepath.Join(base, "processed"),
		"error":     filepath.Join(base, "error"),
		"pdf":       filepath.Join(base, "pdf"),
		"logs":      filepath.Join(base, "logs"),
	}
	for _, d := range dirs {
		_ = os.MkdirAll(d, 0o755)
	}
	_ = os.MkdirAll(adjDir, 0o755)

	keepFile := filepath.Join(adjDir, "keep.pdf")
	delFile := filepath.Join(adjDir, "del.pdf")
	_ = os.WriteFile(keepFile, []byte("keep"), 0o644)
	_ = os.WriteFile(delFile, []byte("del"), 0o644)

	var failAttach atomic.Bool
	failAttach.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	})
	mux.HandleFunc("/emit", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"succeeded":true,"id":"SETT100099","trackId":"trk-del","cufe":"c1","statusMessage":"OK"}`))
	})
	mux.HandleFunc("/cargueAdjuntos", func(w http.ResponseWriter, _ *http.Request) {
		if failAttach.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"succeeded":false,"reasonMessage":"error de prueba"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	cfg := &config.Config{
		Execution:            config.Execution{Mode: config.ModeCommand},
		WatchDirectory:       dirs["in"],
		ProcessedDirectory:   dirs["processed"],
		ErrorDirectory:       dirs["error"],
		PDFOutputDirectory:   dirs["pdf"],
		LogsDirectory:        dirs["logs"],
		AttachmentsDirectory: adjDir,
		AuthURL:              srv.URL + "/token",
		Policy:               "p",
		ClientID:             "cid",
		ClientSecret:         "sec",
		Scope:                "sc",
		EmissionBaseURL:      srv.URL + "/emit",
		AttachmentsURL:       srv.URL + "/cargueAdjuntos",
		NIT:                  830052568,
		Configuracion:        "default",
		TimeoutSeconds:       5,
	}
	tokens := auth.New(auth.Config{
		AuthURL: cfg.AuthURL, Policy: cfg.Policy, ClientID: cfg.ClientID,
		ClientSecret: cfg.ClientSecret, Scope: cfg.Scope,
	}, &http.Client{Timeout: 5 * time.Second}, nil)
	client := api.New(api.Config{
		BaseURL: cfg.EmissionBaseURL, AttachmentsURL: cfg.AttachmentsURL,
		NIT: cfg.NIT, Configuracion: cfg.Configuracion, Timeout: 5 * time.Second,
	}, tokens)
	led, err := ledger.Open(filepath.Join(dirs["logs"], "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer led.Close()
	proc := processor.New(processor.Deps{
		Config: cfg, Client: client, Ledger: led,
		Stability: 5 * time.Millisecond, StabilityTimeout: time.Second,
	})

	// 1) Falla el cargue -> NO debe eliminar keep.pdf.
	xml1 := filepath.Join(dirs["in"], "f1.xml")
	_ = os.WriteFile(xml1, []byte(`<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales><ID>1</ID></Fe>`), 0o644)
	r1 := proc.ProcessWithOptions(context.Background(), xml1, processor.ProcessOptions{
		Attachments:       []string{"keep.pdf"},
		DeleteAttachments: true,
	})
	if r1.AttachmentsUploaded {
		t.Fatal("no debía marcar AttachmentsUploaded")
	}
	if _, err := os.Stat(keepFile); err != nil {
		t.Fatalf("keep.pdf no debió eliminarse cuando falló el envío: %v", err)
	}

	// 2) Cargue exitoso -> SÍ debe eliminar del.pdf.
	failAttach.Store(false)
	xml2 := filepath.Join(dirs["in"], "f2.xml")
	_ = os.WriteFile(xml2, []byte(`<Fe><Adicionales><IncluirAdjuntos>True</IncluirAdjuntos></Adicionales><ID>2</ID></Fe>`), 0o644)
	r2 := proc.ProcessWithOptions(context.Background(), xml2, processor.ProcessOptions{
		Attachments:       []string{"del.pdf"},
		DeleteAttachments: true,
	})
	if !r2.AttachmentsUploaded {
		t.Fatalf("se esperaba AttachmentsUploaded=true: %+v", r2)
	}
	if _, err := os.Stat(delFile); !os.IsNotExist(err) {
		t.Fatalf("del.pdf debió eliminarse tras envío exitoso, err=%v", err)
	}
}
