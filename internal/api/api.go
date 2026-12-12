// Package api is the HTTP client for emission and PDF download.
//
// Error taxonomy drives the retry policy (see Emit):
//
//	*RetryableError    the request provably did not reach the issuer → retry
//	*UnauthorizedError 401 → invalidate token, retry once (not counted)
//	*BusinessError     4xx / succeeded:false → reject, never retry
//	*AmbiguousError    timeout / 500 / read failure after send → never retry
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	maxResponseBytes = 4 << 20
	maxPDFBytes      = 32 << 20
	baseBackoff      = 500 * time.Millisecond
	maxBackoff       = 8 * time.Second
)

// Message is an arbitrary entry of the API `messages` array.
type Message = json.RawMessage

// Emission is the 200 OK contract of /emvieDocumento for a successful issue.
type Emission struct {
	TrackID       string    `json:"trackId"`
	ReasonMessage string    `json:"reasonMessage"`
	StatusMessage string    `json:"statusMessage"`
	Reason        string    `json:"reason"`
	TipoDocumento int       `json:"tipoDocumento"`
	ID            string    `json:"id"`
	CUFE          string    `json:"cufe"`
	URLPDF        string    `json:"urlPdf"`
	URLUBL        string    `json:"urlUbl"`
	URLResponse   string    `json:"urlResponse"`
	QRData        string    `json:"qrData"`
	Succeeded     bool      `json:"succeeded"`
	Messages      []Message `json:"messages"`
	// Raw is the untouched response body, saved as the audit artifact.
	Raw json.RawMessage `json:"-"`
}

// TokenSource is implemented by auth.Provider.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
	Invalidate()
}

// Config is the emission endpoint configuration.
type Config struct {
	BaseURL        string
	AttachmentsURL string
	NIT            int64
	Configuracion  string
	MaxRetries     int
	Timeout        time.Duration
	// PDFWait is the total time budget for PDF download retries; 0 means a
	// single attempt. PDFs appear in S3 seconds after the 200, so the budget is
	// independent from MaxRetries (which governs the non-idempotent POST).
	PDFWait time.Duration
}

// AttachmentResponse is the 200 OK contract of /cargueAdjuntos.
type AttachmentResponse struct {
	ReasonMessage string          `json:"reasonMessage"`
	StatusMessage string          `json:"statusMessage"`
	Reason        string          `json:"reason"`
	Succeeded     bool            `json:"succeeded"`
	Messages      []Message       `json:"messages"`
	Raw           json.RawMessage `json:"-"`
}

// Client sends XML documents and downloads PDFs.
type Client struct {
	cfg    Config
	hc     *http.Client
	tokens TokenSource
	sleep  func(context.Context, time.Duration) error
}

// New builds a Client. sleep is overridable for tests.
func New(cfg Config, tokens TokenSource) *Client {
	return &Client{
		cfg:    cfg,
		tokens: tokens,
		hc:     &http.Client{Timeout: cfg.Timeout},
		sleep:  sleepCtx,
	}
}

// BusinessError is a definitive rejection: HTTP 4xx or succeeded:false.
type BusinessError struct {
	StatusCode    int
	ReasonMessage string
	StatusMessage string
	Reason        string
	Messages      []Message
	Body          []byte
}

func (e *BusinessError) Error() string {
	var b strings.Builder
	if e.StatusCode == http.StatusOK {
		// El emisor usa 200 con succeeded=false para rechazos de negocio.
		b.WriteString("rechazado por la API")
	} else {
		fmt.Fprintf(&b, "HTTP %d", e.StatusCode)
	}
	if msg := e.Message(); msg != "" {
		b.WriteString(": ")
		b.WriteString(msg)
	}
	return b.String()
}

// Message returns the most human-readable detail the API provided. The real
// contract puts the text in reasonMessage/statusMessage, but rejections also
// arrive with those null and the text in reason.
func (e *BusinessError) Message() string {
	for _, candidate := range []string{e.ReasonMessage, e.StatusMessage, e.Reason} {
		if candidate != "" {
			return candidate
		}
	}
	for _, m := range e.Messages {
		if text := messageText(m); text != "" {
			return text
		}
	}
	return ""
}

// RetryableError means the request did not reach the issuer, or (for PDFs) the
// object is not there yet.
type RetryableError struct {
	StatusCode int
	RetryAfter time.Duration
	Cause      error
	// Detail is a human diagnosis from the server body, e.g. "S3 NoSuchKey".
	Detail string
}

func (e *RetryableError) Error() string {
	if e.Detail != "" {
		return "reintentable: " + e.Detail
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("reintentable: HTTP %d", e.StatusCode)
	}
	return "reintentable: " + errText(e.Cause)
}

func (e *RetryableError) Unwrap() error { return e.Cause }

// AmbiguousError means the request was sent but the outcome is unknown.
type AmbiguousError struct {
	StatusCode int
	Cause      error
}

func (e *AmbiguousError) Error() string {
	if e.StatusCode != 0 {
		if e.Cause != nil {
			return fmt.Sprintf("resultado desconocido: HTTP %d: %v (no se reenvía)", e.StatusCode, e.Cause)
		}
		return fmt.Sprintf("resultado desconocido: HTTP %d (no se reenvía)", e.StatusCode)
	}
	return "resultado desconocido: " + errText(e.Cause) + " (no se reenvía)"
}

func (e *AmbiguousError) Unwrap() error { return e.Cause }

// UnauthorizedError is a 401 from the emission endpoint.
type UnauthorizedError struct {
	Detail string
}

func (e *UnauthorizedError) Error() string { return "no autorizado (401): " + e.Detail }

// Emit posts the XML and returns the authorised document.
//
// Retry policy: only RetryableError consumes max_retries; a 401 refreshes the
// token once; ambiguous outcomes are returned immediately for quarantine.
func (c *Client) Emit(ctx context.Context, xmlBody []byte) (*Emission, error) {
	var out *Emission
	err := c.withRetry(ctx, func(token string) error {
		em, err := c.emitOnce(ctx, xmlBody, token)
		if err == nil {
			out = em
		}
		return err
	})
	return out, err
}

// UploadAttachments posts a ZIP archive as multipart/form-data to cargueAdjuntos.
func (c *Client) UploadAttachments(ctx context.Context, trackID, zipFilename string, zipData []byte, sendEmail bool) (*AttachmentResponse, error) {
	if strings.TrimSpace(trackID) == "" {
		return nil, &BusinessError{ReasonMessage: "trackId vacío para cargueAdjuntos"}
	}
	var out *AttachmentResponse
	err := c.withRetry(ctx, func(token string) error {
		resp, err := c.uploadAttachmentsOnce(ctx, trackID, zipFilename, zipData, sendEmail, token)
		if err == nil {
			out = resp
		}
		return err
	})
	return out, err
}

func (c *Client) withRetry(ctx context.Context, fn func(token string) error) error {
	retriesLeft := c.cfg.MaxRetries
	authRetry := true
	attempt := 0
	for {
		token, err := c.tokens.Token(ctx)
		if err != nil {
			return err
		}
		err = fn(token)
		if err == nil {
			return nil
		}
		var ue *UnauthorizedError
		if errors.As(err, &ue) {
			if authRetry && ctx.Err() == nil {
				authRetry = false
				c.tokens.Invalidate()
				continue
			}
			return err
		}
		var re *RetryableError
		if errors.As(err, &re) {
			if retriesLeft <= 0 {
				return err
			}
			retriesLeft--
			wait := backoff(attempt)
			if re.RetryAfter > 0 && re.RetryAfter <= maxBackoff {
				wait = re.RetryAfter
			}
			attempt++
			if serr := c.sleep(ctx, wait); serr != nil {
				return serr
			}
			continue
		}
		return err
	}
}

func (c *Client) emitOnce(ctx context.Context, xmlBody []byte, token string) (*Emission, error) {
	endpoint, err := c.endpoint()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(xmlBody))
	if err != nil {
		return nil, &BusinessError{StatusCode: 0, ReasonMessage: err.Error()}
	}
	req.Header.Set("Content-Type", "application/xml")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	connected := false
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected = true }}
	res, err := c.hc.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		if !connected {
			return nil, &RetryableError{Cause: err}
		}
		return nil, &AmbiguousError{Cause: err}
	}
	defer res.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	switch {
	case res.StatusCode == http.StatusOK:
		if readErr != nil {
			return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: readErr}
		}
		var em Emission
		if err := json.Unmarshal(raw, &em); err != nil {
			return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: fmt.Errorf("respuesta 200 ilegible: %w", err)}
		}
		em.Raw = append(json.RawMessage(nil), raw...)
		if !em.Succeeded {
			be := businessError(res.StatusCode, raw)
			return nil, be
		}
		return &em, nil
	case res.StatusCode == http.StatusUnauthorized:
		return nil, &UnauthorizedError{Detail: snippet(raw)}
	case res.StatusCode == http.StatusTooManyRequests:
		return nil, &RetryableError{StatusCode: res.StatusCode, RetryAfter: parseRetryAfter(res.Header), Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	case res.StatusCode == http.StatusBadGateway, res.StatusCode == http.StatusServiceUnavailable, res.StatusCode == http.StatusGatewayTimeout:
		return nil, &RetryableError{StatusCode: res.StatusCode, Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	case res.StatusCode >= 500:
		return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	default:
		return nil, businessError(res.StatusCode, raw)
	}
}

func (c *Client) uploadAttachmentsOnce(ctx context.Context, trackID, zipFilename string, zipData []byte, sendEmail bool, token string) (*AttachmentResponse, error) {
	endpoint, err := c.attachmentsEndpoint()
	if err != nil {
		return nil, err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if err := mw.WriteField("trackId", trackID); err != nil {
		return nil, &BusinessError{ReasonMessage: "construyendo trackId: " + err.Error()}
	}
	part, err := mw.CreateFormFile("file", zipFilename)
	if err != nil {
		return nil, &BusinessError{ReasonMessage: "construyendo archivo zip: " + err.Error()}
	}
	if _, err := part.Write(zipData); err != nil {
		return nil, &BusinessError{ReasonMessage: "escribiendo archivo zip: " + err.Error()}
	}
	if err := mw.WriteField("enviarCorreo", strconv.FormatBool(sendEmail)); err != nil {
		return nil, &BusinessError{ReasonMessage: "construyendo enviarCorreo: " + err.Error()}
	}
	if err := mw.Close(); err != nil {
		return nil, &BusinessError{ReasonMessage: "cerrando multipart: " + err.Error()}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return nil, &BusinessError{StatusCode: 0, ReasonMessage: err.Error()}
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	connected := false
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected = true }}
	res, err := c.hc.Do(req.WithContext(httptrace.WithClientTrace(req.Context(), trace)))
	if err != nil {
		if !connected {
			return nil, &RetryableError{Cause: err}
		}
		return nil, &AmbiguousError{Cause: err}
	}
	defer res.Body.Close()

	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes))
	switch {
	case res.StatusCode == http.StatusOK || res.StatusCode == http.StatusNoContent:
		if readErr != nil {
			return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: readErr}
		}
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 {
			return &AttachmentResponse{
				Succeeded:     true,
				StatusMessage: fmt.Sprintf("HTTP %d", res.StatusCode),
				Raw:           json.RawMessage(fmt.Sprintf(`{"http_status":%d}`, res.StatusCode)),
			}, nil
		}
		if !json.Valid(trimmed) || trimmed[0] != '{' {
			rawMsg := json.RawMessage(nil)
			if json.Valid(trimmed) {
				rawMsg = append(json.RawMessage(nil), raw...)
			} else {
				rawMsg, _ = json.Marshal(map[string]any{
					"http_status": res.StatusCode,
					"body":        string(trimmed),
				})
			}
			return &AttachmentResponse{
				Succeeded:     true,
				StatusMessage: snippet(trimmed),
				Raw:           rawMsg,
			}, nil
		}
		var ar struct {
			ReasonMessage string    `json:"reasonMessage"`
			StatusMessage string    `json:"statusMessage"`
			Reason        string    `json:"reason"`
			Succeeded     *bool     `json:"succeeded"`
			Messages      []Message `json:"messages"`
		}
		if err := json.Unmarshal(trimmed, &ar); err != nil {
			return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: fmt.Errorf("respuesta 200 ilegible: %w", err)}
		}
		if ar.Succeeded != nil && !*ar.Succeeded {
			return nil, businessError(res.StatusCode, raw)
		}
		return &AttachmentResponse{
			ReasonMessage: ar.ReasonMessage,
			StatusMessage: ar.StatusMessage,
			Reason:        ar.Reason,
			Succeeded:     true,
			Messages:      ar.Messages,
			Raw:           append(json.RawMessage(nil), raw...),
		}, nil
	case res.StatusCode == http.StatusUnauthorized:
		return nil, &UnauthorizedError{Detail: snippet(raw)}
	case res.StatusCode == http.StatusTooManyRequests:
		return nil, &RetryableError{StatusCode: res.StatusCode, RetryAfter: parseRetryAfter(res.Header), Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	case res.StatusCode == http.StatusBadGateway, res.StatusCode == http.StatusServiceUnavailable, res.StatusCode == http.StatusGatewayTimeout:
		return nil, &RetryableError{StatusCode: res.StatusCode, Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	case res.StatusCode >= 500:
		return nil, &AmbiguousError{StatusCode: res.StatusCode, Cause: fmt.Errorf("HTTP %d", res.StatusCode)}
	default:
		return nil, businessError(res.StatusCode, raw)
	}
}

func (c *Client) attachmentsEndpoint() (string, error) {
	if strings.TrimSpace(c.cfg.AttachmentsURL) == "" {
		return "", &BusinessError{ReasonMessage: "attachments_url no configurada"}
	}
	u, err := url.Parse(c.cfg.AttachmentsURL)
	if err != nil {
		return "", &BusinessError{ReasonMessage: "attachments_url inválida: " + err.Error()}
	}
	return u.String(), nil
}

// maxPDFAttempts caps the PDF retry loop so a long budget cannot turn into an
// unbounded number of S3 requests.
const maxPDFAttempts = 12

// DownloadPDF fetches the presigned urlPdf. GET is idempotent, so a transient
// 404 (the issuer generates the PDF asynchronously) is retried inside PDFWait.
// A 403 (policy, bad signature, expired link) is terminal and never retried.
func (c *Client) DownloadPDF(ctx context.Context, rawURL string) ([]byte, error) {
	deadline := time.Now().Add(c.cfg.PDFWait)
	for attempt := 0; ; attempt++ {
		data, err := c.getPDF(ctx, rawURL)
		if err == nil {
			return data, nil
		}
		var re *RetryableError
		if !errors.As(err, &re) {
			return nil, err
		}
		if c.cfg.PDFWait <= 0 || attempt+1 >= maxPDFAttempts {
			return nil, err
		}
		wait := backoff(attempt)
		if re.RetryAfter > 0 && re.RetryAfter <= maxBackoff {
			wait = re.RetryAfter
		}
		if !time.Now().Add(wait).Before(deadline) {
			return nil, fmt.Errorf("PDF no disponible tras %s: %w", c.cfg.PDFWait, err)
		}
		if serr := c.sleep(ctx, wait); serr != nil {
			return nil, serr
		}
	}
}

func (c *Client) getPDF(ctx context.Context, rawURL string) ([]byte, error) {
	// A link past its Expires never works: do not even spend a request.
	if expiry, expired := URLExpiry(rawURL, time.Now()); expired {
		return nil, &BusinessError{
			ReasonMessage: fmt.Sprintf("firma caducada (expiró %s): descargue el PDF desde el portal", expiry.Format("15:04:05")),
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, &BusinessError{ReasonMessage: "urlPdf inválida: " + err.Error()}
	}
	// A signed URL: no bearer token, no cookies.
	res, err := c.hc.Do(req)
	if err != nil {
		return nil, &RetryableError{Cause: err}
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		data, err := io.ReadAll(io.LimitReader(res.Body, maxPDFBytes))
		if err != nil {
			return nil, &RetryableError{Cause: err}
		}
		if len(data) == 0 {
			// A zero-byte 200 is a glitch, not evidence: retry while budget lasts.
			return nil, &RetryableError{Detail: "respuesta 200 sin contenido", Cause: errors.New("PDF vacío")}
		}
		return data, nil
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<10))
	return nil, pdfError(res.StatusCode, raw)
}

// pdfError classifies an S3/Gateway failure. 404 (NoSuchKey) means the issuer
// has not published the object yet, so it is retryable; 403 means the link is
// not usable (policy, signature, expiry) and retrying would only waste time.
func pdfError(status int, raw []byte) error {
	var s3 struct {
		Code    string `xml:"Code"`
		Message string `xml:"Message"`
	}
	detail := ""
	if err := xml.Unmarshal(raw, &s3); err == nil && s3.Code != "" {
		detail = "S3 " + s3.Code
		if s3.Message != "" {
			detail += ": " + s3.Message
		}
	}
	if detail == "" {
		detail = fmt.Sprintf("HTTP %d", status)
		if body := snippet(raw); body != "(cuerpo vacío)" {
			detail += " " + body
		}
	}
	switch {
	case status == http.StatusForbidden:
		if strings.Contains(strings.ToLower(detail), "expired") {
			detail += " (firma caducada: descargue el PDF desde el portal)"
		}
		return &BusinessError{StatusCode: status, ReasonMessage: detail, Body: raw}
	case status == http.StatusNotFound, status == http.StatusTooManyRequests, status >= 500:
		return &RetryableError{StatusCode: status, Detail: detail, Cause: fmt.Errorf("HTTP %d", status)}
	default:
		return &BusinessError{StatusCode: status, ReasonMessage: detail, Body: raw}
	}
}

// URLExpiry reads the S3 presigned "Expires" query parameter.
func URLExpiry(rawURL string, now time.Time) (time.Time, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return time.Time{}, false
	}
	v := u.Query().Get("Expires")
	if v == "" {
		return time.Time{}, false
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	expiry := time.Unix(secs, 0)
	return expiry, !now.Before(expiry)
}

func (c *Client) endpoint() (string, error) {
	u, err := url.Parse(c.cfg.BaseURL)
	if err != nil {
		return "", &BusinessError{ReasonMessage: "emission_base_url inválida: " + err.Error()}
	}
	q := u.Query()
	q.Set("nit", strconv.FormatInt(c.cfg.NIT, 10))
	q.Set("configuracion", c.cfg.Configuracion)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func businessError(status int, raw []byte) *BusinessError {
	be := &BusinessError{StatusCode: status, Body: append([]byte(nil), raw...)}
	var payload struct {
		ReasonMessage string    `json:"reasonMessage"`
		StatusMessage string    `json:"statusMessage"`
		Reason        string    `json:"reason"`
		Messages      []Message `json:"messages"`
	}
	if err := json.Unmarshal(raw, &payload); err == nil {
		be.ReasonMessage = payload.ReasonMessage
		be.StatusMessage = payload.StatusMessage
		be.Reason = payload.Reason
		for _, m := range payload.Messages {
			// El API envía [null] cuando no hay mensajes: no es evidencia útil.
			if text := strings.TrimSpace(string(m)); text != "" && text != "null" {
				be.Messages = append(be.Messages, m)
			}
		}
	}
	return be
}

// messageText extracts the readable text of one entry of `messages`.
func messageText(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	for _, key := range []string{"message", "description", "reason", "msg", "detail"} {
		if v, ok := obj[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func parseRetryAfter(h http.Header) time.Duration {
	if h == nil {
		return 0
	}
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func backoff(attempt int) time.Duration {
	return min(baseBackoff<<min(attempt, 5), maxBackoff)
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func snippet(b []byte) string {
	s := strings.Join(strings.Fields(string(b)), " ")
	if len(s) > 400 {
		s = s[:400] + "…"
	}
	if s == "" {
		return "(cuerpo vacío)"
	}
	return s
}

func errText(err error) string {
	if err == nil {
		return "(sin detalle)"
	}
	return err.Error()
}
