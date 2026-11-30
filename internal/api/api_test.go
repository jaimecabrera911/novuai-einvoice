package api

import (
	"context"
	"encoding/json"
	"errors"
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

	data, err := newTestClient(srv.URL, &fakeTokens{}, 2, nil).DownloadPDF(context.Background(), srv.URL+"/pdf.pdf")
	if err != nil {
		t.Fatalf("DownloadPDF: %v", err)
	}
	if string(data) != "%PDF-1.4 fake" {
		t.Fatalf("contenido = %q", data)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2", got)
	}
}

func TestDownloadPDFNotFoundIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.NotFound(w, r)
	}))
	defer srv.Close()

	_, err := newTestClient(srv.URL, &fakeTokens{}, 3, nil).DownloadPDF(context.Background(), srv.URL+"/missing.pdf")
	if err == nil || !strings.Contains(err.Error(), "PDF") {
		t.Fatalf("se esperaba error de descarga, se obtuvo %v", err)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("peticiones = %d, se esperaba 1 (404 no es reintentable)", got)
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
