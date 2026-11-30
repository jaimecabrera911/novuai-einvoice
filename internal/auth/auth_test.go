package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func tokenServer(t *testing.T, expiresIn int64, hits *int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.Method != http.MethodPost {
			t.Errorf("método = %s", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("content-type = %q", got)
		}
		q := r.URL.Query()
		if q.Get("p") != "B2C_1A_POLICY" || q.Get("saasTenantId") != "tenant" || q.Get("apiKey") != "key" {
			t.Errorf("query params = %v", q)
		}
		if len(r.Cookies()) != 0 {
			t.Errorf("no se deben enviar cookies")
		}
		_ = r.ParseForm()
		for _, field := range []string{"grant_type", "client_id", "client_secret", "scope"} {
			if r.PostForm.Get(field) == "" {
				t.Errorf("falta el campo %s", field)
			}
		}
		if r.PostForm.Get("grant_type") != "client_credentials" {
			t.Errorf("grant_type = %q", r.PostForm.Get("grant_type"))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok-` + url.QueryEscape(time.Now().Format("150405.000")) + `","token_type":"Bearer","expires_in":` + itoa(expiresIn) + `}`))
	}))
}

func itoa(v int64) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

func newProvider(t *testing.T, srv *httptest.Server, now func() time.Time) *Provider {
	return New(Config{
		AuthURL:      srv.URL,
		Policy:       "B2C_1A_POLICY",
		SaaSTenantID: "tenant",
		APIKey:       "key",
		ClientID:     "client",
		ClientSecret: "secret",
		Scope:        "scope",
	}, srv.Client(), now)
}

func TestTokenIsCached(t *testing.T) {
	hits := 0
	srv := tokenServer(t, 3600, &hits)
	defer srv.Close()
	p := newProvider(t, srv, nil)

	first, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	second, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if first != second {
		t.Fatalf("token distinto: %q vs %q", first, second)
	}
	if hits != 1 {
		t.Fatalf("peticiones = %d, se esperaba 1 (caché)", hits)
	}
}

func TestTokenRefreshesInsideSkew(t *testing.T) {
	hits := 0
	srv := tokenServer(t, 30, &hits) // expires_in < 60s de margen
	defer srv.Close()
	p := newProvider(t, srv, nil)

	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if hits != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2 (renovación por margen)", hits)
	}
}

func TestInvalidateForcesRefresh(t *testing.T) {
	hits := 0
	srv := tokenServer(t, 3600, &hits)
	defer srv.Close()
	p := newProvider(t, srv, nil)

	first, _ := p.Token(context.Background())
	p.Invalidate()
	second, err := p.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if hits != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2", hits)
	}
	_ = first
	_ = second
}

func TestTokenErrorIsTyped(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
	}))
	defer srv.Close()
	p := newProvider(t, srv, nil)

	_, err := p.Token(context.Background())
	if err == nil {
		t.Fatal("se esperaba error")
	}
	if _, ok := err.(*Error); !ok {
		t.Fatalf("tipo = %T, se esperaba *auth.Error", err)
	}
	if hits != 1 {
		t.Fatalf("peticiones = %d", hits)
	}
}

func TestExpiresOnWins(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("Content-Type", "application/json")
		// expires_in enorme, pero expires_on ya vencido → siempre renueva.
		_, _ = w.Write([]byte(`{"access_token":"tok","expires_in":999999,"expires_on":1000}`))
	}))
	defer srv.Close()
	p := newProvider(t, srv, func() time.Time { return time.Unix(5000, 0) })

	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if _, err := p.Token(context.Background()); err != nil {
		t.Fatalf("Token: %v", err)
	}
	if hits != 2 {
		t.Fatalf("peticiones = %d, se esperaba 2 (expires_on manda)", hits)
	}
}

func TestTokenErrorSurfacesB2CDescription(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_client","error_description":"AADB2C90018: The client id 'x' is not registered.\r\nCorrelation ID: abc\r\n"}`))
	}))
	defer srv.Close()
	p := newProvider(t, srv, nil)

	_, err := p.Token(context.Background())
	if err == nil {
		t.Fatal("se esperaba error")
	}
	msg := err.Error()
	for _, want := range []string{"invalid_client", "AADB2C90018", "HTTP 400"} {
		if !strings.Contains(msg, want) {
			t.Errorf("el mensaje no incluye %q: %s", want, msg)
		}
	}
	if strings.Contains(msg, "Correlation ID") {
		t.Errorf("el mensaje debe quedarse en la primera línea: %s", msg)
	}
}
