package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeTokens struct {
	mu            sync.Mutex
	calls         int
	invalidations int
}

func (f *fakeTokens) Token(context.Context) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return "tok" + strconv.Itoa(f.calls), nil
}

func (f *fakeTokens) Invalidate() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.invalidations++
}

func newTestClient(srvURL string, tokens TokenSource, retries int, sleeps *int) *Client {
	c := New(Config{
		BaseURL:       srvURL + "/emit",
		NIT:           830052568,
		Configuracion: "default",
		MaxRetries:    retries,
		Timeout:       2 * time.Second,
	}, tokens)
	c.sleep = func(ctx context.Context, d time.Duration) error {
		if sleeps != nil {
			*sleeps++
		}
		return nil
	}
	return c
}

const feXML = `<Fe><Factura><ID>SETT100065</ID></Factura></Fe>`

func TestEmitSuccessSendsContract(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("nit"); got != "830052568" {
			t.Errorf("nit = %q", got)
		}
		if got := r.URL.Query().Get("configuracion"); got != "default" {
			t.Errorf("configuracion = %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer tok1" {
			t.Errorf("authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/xml" {
			t.Errorf("content-type = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("accept = %q", got)
		}
		raw := make([]byte, r.ContentLength)
		_, _ = r.Body.Read(raw)
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"trackId":"t1","statusMessage":"autorizada","id":"SETT100065","cufe":"cufe1","urlPdf":"http://example/pdf","succeeded":true,"messages":[]}`))
	}))
	defer srv.Close()

	em, err := newTestClient(srv.URL, &fakeTokens{}, 2, nil).Emit(context.Background(), []byte(feXML))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if em.ID != "SETT100065" || em.CUFE != "cufe1" || !em.Succeeded {
		t.Fatalf("respuesta inesperada: %+v", em)
	}
	if body != feXML {
		t.Errorf("cuerpo enviado = %q", body)
	}
	if len(em.Raw) == 0 {
		t.Error("Raw vacío: no se guardaría el JSON de auditoría")
	}
}

func TestEmitBusinessErrorOnSucceededFalse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"succeeded":false,"reasonMessage":"NIT no autorizado","statusMessage":"rechazada","messages":[{"code":"FAB01"}]}`))
	}))
	defer srv.Close()

	_, err := newTestClient(srv.URL, &fakeTokens{}, 2, nil).Emit(context.Background(), []byte(feXML))
	var be *BusinessError
	if !errors.As(err, &be) {
		t.Fatalf("se esperaba *BusinessError, se obtuvo %T: %v", err, err)
	}
	if be.ReasonMessage != "NIT no autorizado" || len(be.Messages) != 1 {
		t.Fatalf("detalle incompleto: %+v", be)
	}
}

func TestEmitBusinessErrorOn400(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"reasonMessage":"XML inválido"}`))
	}))
	defer srv.Close()

	_, err := newTestClient(srv.URL, &fakeTokens{}, 2, nil).Emit(context.Background(), []byte(feXML))
	var be *BusinessError
	if !errors.As(err, &be) || be.StatusCode != 400 {
		t.Fatalf("se esperaba *BusinessError 400, se obtuvo %T: %v", err, err)
	}
}

func TestEmitAmbiguousOn500IsNeverRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	sleeps := 0
	_, err := newTestClient(srv.URL, &fakeTokens{}, 3, &sleeps).Emit(context.Background(), []byte(feXML))
	var ae *AmbiguousError
	if !errors.As(err, &ae) {
		t.Fatalf("se esperaba *AmbiguousError, se obtuvo %T: %v", err, err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("peticiones = %d, se esperaba 1 (nunca reenviar un resultado desconocido)", got)
	}
	if sleeps != 0 {
		t.Fatalf("sleeps = %d, se esperaba 0", sleeps)
	}
}

func TestEmitRetries503ThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{"id":"SETT1","succeeded":true}`))
	}))
	defer srv.Close()

	em, err := newTestClient(srv.URL, &fakeTokens{}, 2, nil).Emit(context.Background(), []byte(feXML))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if em.ID != "SETT1" {
		t.Fatalf("id = %q", em.ID)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2", got)
	}
}

func TestEmitExhaustsRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	sleeps := 0
	_, err := newTestClient(srv.URL, &fakeTokens{}, 2, &sleeps).Emit(context.Background(), []byte(feXML))
	var re *RetryableError
	if !errors.As(err, &re) {
		t.Fatalf("se esperaba *RetryableError, se obtuvo %T: %v", err, err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("peticiones = %d, se esperaba 3 (1 + max_retries)", got)
	}
	if sleeps != 2 {
		t.Fatalf("sleeps = %d, se esperaba 2", sleeps)
	}
}

func TestEmitRefreshesTokenOn401(t *testing.T) {
	tokens := &fakeTokens{}
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") == "Bearer tok1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"id":"SETT2","succeeded":true}`))
	}))
	defer srv.Close()

	em, err := newTestClient(srv.URL, tokens, 2, nil).Emit(context.Background(), []byte(feXML))
	if err != nil {
		t.Fatalf("Emit: %v", err)
	}
	if em.ID != "SETT2" {
		t.Fatalf("id = %q", em.ID)
	}
	if tokens.invalidations != 1 {
		t.Fatalf("invalidaciones = %d, se esperaba 1", tokens.invalidations)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2", got)
	}
}

func TestEmitDialErrorIsRetried(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	url := srv.URL
	srv.Close() // connection refused from now on

	sleeps := 0
	_, err := newTestClient(url, &fakeTokens{}, 2, &sleeps).Emit(context.Background(), []byte(feXML))
	var re *RetryableError
	if !errors.As(err, &re) {
		t.Fatalf("se esperaba *RetryableError, se obtuvo %T: %v", err, err)
	}
	if sleeps != 2 {
		t.Fatalf("sleeps = %d, se esperaba 2 (la petición nunca llegó)", sleeps)
	}
}

func TestDownloadPDF(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Errorf("la URL prefirmada no debe llevar Authorization")
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("%PDF-1.4 fake"))
	}))
	defer srv.Close()

	c := newTestClient(srv.URL, &fakeTokens{}, 0, nil)
	c.cfg.PDFWait = time.Second // el PDF tiene su propio presupuesto, no max_retries
	data, err := c.DownloadPDF(context.Background(), srv.URL+"/pdf.pdf")
	if err != nil {
		t.Fatalf("DownloadPDF: %v", err)
	}
	if string(data) != "%PDF-1.4 fake" {
		t.Fatalf("contenido = %q", data)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2 (5xx es reintentable)", got)
	}
}

func TestDownloadPDFStopsWhenContextCancelled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(s3NotFound))
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := pdfClient(srv.URL, 30*time.Second)
	c.sleep = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }

	if _, err := c.DownloadPDF(ctx, srv.URL+"/doc.pdf"); err == nil {
		t.Fatal("se esperaba que la cancelación cortara la espera")
	}
}

func TestBusinessErrorParsesPayload(t *testing.T) {
	be := businessError(200, []byte(`{"reasonMessage":"r","statusMessage":"s","reason":"x","messages":[{"a":1},{"b":2}]}`))
	var parsed map[string]any
	if err := json.Unmarshal(be.Body, &parsed); err != nil {
		t.Fatalf("Body no es JSON válido: %v", err)
	}
	if be.ReasonMessage != "r" || len(be.Messages) != 2 {
		t.Fatalf("parseo incompleto: %+v", be)
	}
	if !strings.Contains(be.Error(), "r") {
		t.Fatalf("Error() sin motivo: %s", be.Error())
	}
}

func TestBusinessErrorUsesReasonWhenMessagesAreNull(t *testing.T) {
	// Contrato real observado: 200 + succeeded=false, reasonMessage/statusMessage
	// null, texto en reason, messages:[null].
	be := businessError(200, []byte(`{"reasonMessage":null,"statusMessage":null,"reason":"No fue posible generar el encabezado del archivo de integración","succeeded":false,"messages":[null]}`))
	if be.ReasonMessage != "" {
		t.Fatalf("reasonMessage debe quedarse como lo envía la API, se obtuvo %q", be.ReasonMessage)
	}
	if len(be.Messages) != 0 {
		t.Fatalf("los mensajes null deben filtrarse, quedaron %d", len(be.Messages))
	}
	msg := be.Error()
	if !strings.Contains(msg, "No fue posible generar el encabezado") {
		t.Fatalf("Error() debe usar reason: %s", msg)
	}
	if strings.Contains(msg, `"trackId"`) || strings.Contains(msg, "HTTP 200") {
		t.Fatalf("Error() no debe volcar el JSON ni decir HTTP 200: %s", msg)
	}
	if be.Message() != "No fue posible generar el encabezado del archivo de integración" {
		t.Fatalf("Message() = %q", be.Message())
	}
}

func TestBusinessErrorMessageFromMessagesArray(t *testing.T) {
	be := businessError(400, []byte(`{"messages":[{"code":"FAB01","message":"El NIT no está autorizado"}]}`))
	if !strings.Contains(be.Error(), "El NIT no está autorizado") {
		t.Fatalf("Error() = %s", be.Error())
	}
}

const s3NotFound = `<Error><Code>NoSuchKey</Code><Message>The specified key does not exist.</Message></Error>`

func pdfClient(srvURL string, budget time.Duration) *Client {
	c := New(Config{BaseURL: srvURL + "/emit", MaxRetries: 0, Timeout: 2 * time.Second, PDFWait: budget}, &fakeTokens{})
	c.sleep = func(context.Context, time.Duration) error { return nil }
	return c
}

func TestDownloadPDFRetries404UntilPublished(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(s3NotFound))
			return
		}
		_, _ = w.Write([]byte("%PDF-1.3 listo"))
	}))
	defer srv.Close()

	data, err := pdfClient(srv.URL, 5*time.Second).DownloadPDF(context.Background(), srv.URL+"/doc.pdf")
	if err != nil {
		t.Fatalf("DownloadPDF: %v", err)
	}
	if string(data) != "%PDF-1.3 listo" {
		t.Fatalf("contenido = %q", data)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("peticiones = %d, se esperaban 3 (404 es transitorio)", got)
	}
}

func TestDownloadPDFZeroBudgetIsOneAttempt(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(s3NotFound))
	}))
	defer srv.Close()

	_, err := pdfClient(srv.URL, 0).DownloadPDF(context.Background(), srv.URL+"/doc.pdf")
	if err == nil {
		t.Fatal("se esperaba error")
	}
	if !strings.Contains(err.Error(), "NoSuchKey") {
		t.Fatalf("el mensaje debe nombrar el código S3: %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("peticiones = %d, con presupuesto 0 se esperaba 1", got)
	}
}

func TestDownloadPDFGivesUpAfterBudget(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(s3NotFound))
	}))
	defer srv.Close()

	_, err := pdfClient(srv.URL, 5*time.Second).DownloadPDF(context.Background(), srv.URL+"/doc.pdf")
	if err == nil {
		t.Fatal("se esperaba error")
	}
	if !strings.Contains(err.Error(), "no disponible tras") {
		t.Fatalf("mensaje = %v", err)
	}
	if got := calls.Load(); got < 2 || got > maxPDFAttempts {
		t.Fatalf("peticiones = %d, fuera de rango (2..%d)", got, maxPDFAttempts)
	}
}

func TestDownloadPDF403IsTerminal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code><Message>Request has expired</Message></Error>`))
	}))
	defer srv.Close()

	_, err := pdfClient(srv.URL, 30*time.Second).DownloadPDF(context.Background(), srv.URL+"/doc.pdf")
	if err == nil {
		t.Fatal("se esperaba error")
	}
	if !strings.Contains(err.Error(), "AccessDenied") || !strings.Contains(err.Error(), "caducada") {
		t.Fatalf("mensaje = %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("peticiones = %d, un 403 no se reintenta", got)
	}
}

func TestDownloadPDFExpiredURLIsNotRequested(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte("%PDF"))
	}))
	defer srv.Close()

	past := time.Now().Add(-time.Hour).Unix()
	url := fmt.Sprintf("%s/doc.pdf?Expires=%d&Signature=x", srv.URL, past)
	_, err := pdfClient(srv.URL, 5*time.Second).DownloadPDF(context.Background(), url)
	if err == nil || !strings.Contains(err.Error(), "caducada") {
		t.Fatalf("se esperaba error de firma caducada, se obtuvo %v", err)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("peticiones = %d, no debe gastar una petición", got)
	}
}

func TestURLExpiry(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	if _, expired := URLExpiry("https://x/y.pdf", now); expired {
		t.Fatal("una URL sin Expires no caduca")
	}
	exp, expired := URLExpiry(fmt.Sprintf("https://x/y.pdf?Expires=%d", now.Add(time.Minute).Unix()), now)
	if expired || !exp.After(now) {
		t.Fatalf("expiry=%v expired=%v", exp, expired)
	}
	if _, expired := URLExpiry(fmt.Sprintf("https://x/y.pdf?Expires=%d", now.Add(-time.Second).Unix()), now); !expired {
		t.Fatal("debe detectar la caducidad")
	}
}

func TestUploadAttachmentsMultipartAndRetry(t *testing.T) {
	var calls atomic.Int32
	var gotTrackID, gotSendEmail, gotFileName string
	var gotFileBytes []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Fatalf("ParseMultipartForm: %v", err)
		}
		gotTrackID = r.FormValue("trackId")
		gotSendEmail = r.FormValue("enviarCorreo")
		f, hdr, err := r.FormFile("file")
		if err != nil {
			t.Fatalf("FormFile: %v", err)
		}
		defer f.Close()
		gotFileName = hdr.Filename
		gotFileBytes, _ = io.ReadAll(f)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"succeeded":true,"statusMessage":"Adjuntos cargados"}`))
	}))
	defer srv.Close()

	tok := &fakeTokens{}
	c := New(Config{
		BaseURL:        srv.URL + "/emit",
		AttachmentsURL: srv.URL + "/cargueAdjuntos",
		MaxRetries:     0,
		Timeout:        2 * time.Second,
	}, tok)

	resp, err := c.UploadAttachments(context.Background(), "track-123", "SETT100017_adjuntos.zip", []byte("PK-zip-data"), true)
	if err != nil {
		t.Fatalf("UploadAttachments: %v", err)
	}
	if !resp.Succeeded || resp.StatusMessage != "Adjuntos cargados" {
		t.Fatalf("respuesta inesperada: %+v", resp)
	}
	if gotTrackID != "track-123" || gotSendEmail != "true" || gotFileName != "SETT100017_adjuntos.zip" || string(gotFileBytes) != "PK-zip-data" {
		t.Fatalf("form recibido: trackId=%q enviarCorreo=%q file=%q bytes=%q", gotTrackID, gotSendEmail, gotFileName, gotFileBytes)
	}
	if tok.invalidations != 1 {
		t.Fatalf("invalidations = %d, se esperaba 1 por 401", tok.invalidations)
	}
}

func TestUploadAttachmentsEmpty200Succeeds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := New(Config{
		BaseURL:        srv.URL + "/emit",
		AttachmentsURL: srv.URL + "/cargueAdjuntos",
		Timeout:        2 * time.Second,
	}, &fakeTokens{})

	resp, err := c.UploadAttachments(context.Background(), "track-123", "adj.zip", []byte("PK"), true)
	if err != nil {
		t.Fatalf("UploadAttachments 200 vacío falló: %v", err)
	}
	if !resp.Succeeded {
		t.Fatalf("se esperaba Succeeded=true, got %+v", resp)
	}
}
