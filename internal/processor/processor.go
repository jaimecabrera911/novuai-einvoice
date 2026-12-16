// Package processor is the trigger-agnostic engine: one XML in, one verdict out.
package processor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"novuai-einvoice/internal/api"
	"novuai-einvoice/internal/auth"
	"novuai-einvoice/internal/config"
	"novuai-einvoice/internal/fsx"
	"novuai-einvoice/internal/ledger"
	"novuai-einvoice/internal/store"
)

// Status is the verdict for one file.
type Status string

const (
	StatusProcessed Status = "processed" // authorised (now or via ledger replay)
	StatusFailed    Status = "failed"    // rejected, ambiguous, malformed or unreadable
)

// Result is what the CLI reports and what decides the exit code.
type Result struct {
	File                string
	Path                string
	Status              Status
	ID                  string
	CUFE                string
	TrackID             string
	PDF                 string
	AttachmentsUploaded bool
	Detail              string
	StatusMessage       string // statusMessage del API cuando respondió 200
	Warnings            []string
	Left                bool // file stays in watch_directory (retry later)
	AuthFailure         bool
	Duration            time.Duration
}

// Step names an internal stage of Process. It is reported through
// Deps.Progress so a trigger can show the operator what is happening; it never
// changes an outcome. StepDone closes the sequence for one file.
type Step string

const (
	StepCheck       Step = "check"       // waiting for a stable file and reading it
	StepValidate    Step = "validate"    // XML and attachment checks
	StepReplay      Step = "replay"      // already authorised: completing without POST
	StepSend        Step = "send"        // authentication + emission POST
	StepRecord      Step = "record"      // ledger + response artifact
	StepAttachments Step = "attachments" // cargueAdjuntos upload
	StepPDF         Step = "pdf"         // comprobante download
	StepArchive     Step = "archive"     // moving the XML to processed/ or error/
	StepDone        Step = "done"        // Process is about to return
)

// Deps are the processor collaborators.
type Deps struct {
	Config *config.Config
	Client *api.Client
	Ledger *ledger.Ledger
	Store  *store.Store
	Log    *slog.Logger
	Now    func() time.Time
	// Stability is the quiet window used to consider a file fully written.
	Stability        time.Duration
	StabilityTimeout time.Duration
	// Progress, when set, is called synchronously at every Step. Optional.
	Progress func(file string, step Step)
}

// Processor implements the dual-mode engine.
type Processor struct {
	cfg              *config.Config
	client           *api.Client
	led              *ledger.Ledger
	store            *store.Store
	log              *slog.Logger
	now              func() time.Time
	stability        time.Duration
	stabilityTimeout time.Duration
	onProgress       func(file string, step Step)
}

// New builds a Processor.
func New(d Deps) *Processor {
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Stability <= 0 {
		d.Stability = 200 * time.Millisecond
	}
	if d.StabilityTimeout <= 0 {
		d.StabilityTimeout = 15 * time.Second
	}
	return &Processor{
		cfg:              d.Config,
		client:           d.Client,
		led:              d.Ledger,
		store:            d.Store,
		log:              d.Log,
		now:              d.Now,
		stability:        d.Stability,
		stabilityTimeout: d.StabilityTimeout,
		onProgress:       d.Progress,
	}
}

func (p *Processor) progress(file string, step Step) {
	if p.onProgress != nil {
		p.onProgress(file, step)
	}
}

// ProcessOptions configures optional attachment handling for ProcessWithOptions.
type ProcessOptions struct {
	Attachments       []string
	DeleteAttachments bool
}

// Process handles a single XML file. It never returns an error: every outcome
// is a Result so the caller keeps processing the batch.
func (p *Processor) Process(ctx context.Context, path string) Result {
	return p.ProcessWithOptions(ctx, path, ProcessOptions{})
}

// ProcessWithAttachments handles a single XML file and, when attachments is
// non-empty, validates <Adicionales><IncluirAdjuntos>, prepares the attachment
// payload from attachments_directory and uploads it to cargueAdjuntos.
func (p *Processor) ProcessWithAttachments(ctx context.Context, path string, attachments []string) Result {
	return p.ProcessWithOptions(ctx, path, ProcessOptions{Attachments: attachments})
}

// ProcessWithOptions handles a single XML file with attachment and cleanup options.
func (p *Processor) ProcessWithOptions(ctx context.Context, path string, opts ProcessOptions) Result {
	attachments := opts.Attachments
	started := time.Now()
	res := &Result{File: filepath.Base(path), Path: path}
	finish := func() Result {
		res.Duration = time.Since(started)
		p.progress(res.File, StepDone)
		return *res
	}
	p.progress(res.File, StepCheck)
	failLeft := func(format string, args ...any) Result {
		res.Status = StatusFailed
		res.Detail = fmt.Sprintf(format, args...)
		res.Left = true
		return finish()
	}

	if err := fsx.WaitStable(ctx, path, p.stability, p.stabilityTimeout); err != nil {
		p.saveError(store.ErrorRecord{
			FileName:  res.File,
			ErrorKind: "io",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		return failLeft("%v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		p.saveError(store.ErrorRecord{
			FileName:  res.File,
			ErrorKind: "io",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		return failLeft("lectura: %v", err)
	}
	sum := hash(data)
	p.progress(res.File, StepValidate)

	var att attachmentPayload
	if len(attachments) > 0 {
		ok, err := HasIncludeAttachments(data)
		if err != nil {
			p.recordFailure(path, sum, failureArtifact{
				Kind: "malformed_xml",
				File: res.File,
				Hash: sum,
				When: p.now(),
				Err:  err.Error(),
			}, "_error.json")
			res.Status = StatusFailed
			res.Detail = err.Error()
			p.moveToError(path, res)
			return finish()
		}
		if !ok {
			return failLeft("el XML no contiene <Adicionales><IncluirAdjuntos>true</IncluirAdjuntos></Adicionales>")
		}
		att, err = PrepareAttachments(p.cfg.AttachmentsDirectory, attachments)
		if err != nil {
			p.saveError(store.ErrorRecord{
				SHA256:    sum,
				FileName:  res.File,
				ErrorKind: "attachments",
				Message:   err.Error(),
				Timestamp: p.now(),
			})
			p.log.Error("adjuntos no disponibles; el XML queda en espera",
				"archivo", res.File, "detalle", err.Error())
			return failLeft("adjuntos: %v", err)
		}
	}

	if p.led != nil {
		if entry, ok := p.led.Get(sum); ok && entry.State == ledger.StateAuthorized {
			return p.replay(ctx, path, entry, att, opts.DeleteAttachments, res, finish)
		}
	}

	if err := ParseFe(data); err != nil {
		p.recordFailure(path, sum, failureArtifact{
			Kind: "malformed_xml",
			File: res.File,
			Hash: sum,
			When: p.now(),
			Err:  err.Error(),
		}, "_error.json")
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusFalloDefinitivo,
			Substatus: "malformed",
			LastError: err.Error(),
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:    sum,
			FileName:  res.File,
			ErrorKind: "xml",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		res.Status = StatusFailed
		res.Detail = err.Error()
		p.moveToError(path, res)
		return finish()
	}

	p.progress(res.File, StepSend)
	em, err := p.client.Emit(ctx, data)
	if err != nil {
		return p.handleEmitError(ctx, path, sum, res, finish, err)
	}

	res.ID = em.ID
	res.CUFE = em.CUFE
	res.TrackID = em.TrackID
	res.StatusMessage = em.StatusMessage
	res.Status = StatusProcessed
	p.progress(res.File, StepRecord)

	if p.led != nil {
		if err := p.led.Append(ledger.Entry{
			SHA256: sum, State: ledger.StateAuthorized, File: res.File,
			ID: em.ID, CUFE: em.CUFE, TrackID: em.TrackID, URLPDF: em.URLPDF, StatusMessage: em.StatusMessage,
		}); err != nil {
			res.Warnings = append(res.Warnings, "ledger no actualizado: "+err.Error())
		}
	}
	if _, err := p.writeJSON(p.cfg.LogsDirectory, artifactName(em.ID)+"_response.json", em.Raw); err != nil {
		res.Warnings = append(res.Warnings, "respuesta JSON no guardada: "+err.Error())
	}
	if len(att.data) > 0 {
		p.uploadAttachments(ctx, res, em.ID, em.TrackID, att, opts.DeleteAttachments)
	}
	p.attachPDF(ctx, res, sum, em.ID, res.File, em.URLPDF)
	p.saveInvoice(store.InvoiceRecord{
		SHA256:        sum,
		InvoiceID:     em.ID,
		FileName:      res.File,
		CUFE:          em.CUFE,
		TrackID:       em.TrackID,
		Status:        store.StatusEnviado,
		Substatus:     "authorized",
		StatusMessage: em.StatusMessage,
		PDFDownloaded: res.PDF != "",
		PDFPath:       res.PDF,
		URLPDF:        em.URLPDF,
		Timestamp:     p.now(),
	})

	// The XML moves last: if this fails, the ledger stops a second POST.
	p.progress(res.File, StepArchive)
	if _, err := fsx.Move(path, p.cfg.ProcessedDirectory); err != nil {
		res.Warnings = append(res.Warnings, "XML no movido a processed (el ledger evita reenvíos): "+err.Error())
	}
	p.log.Info("documento autorizado", "id", em.ID, "cufe", em.CUFE,
		"archivo", res.File, "status", em.StatusMessage)
	return finish()
}

// replay completes a document that was already authorised (crash after emit).
func (p *Processor) replay(ctx context.Context, path string, entry ledger.Entry, att attachmentPayload, deleteOnSuccess bool, res *Result, finish func() Result) Result {
	res.Status = StatusProcessed
	res.ID = entry.ID
	res.CUFE = entry.CUFE
	res.TrackID = entry.TrackID
	res.StatusMessage = entry.StatusMessage
	res.Detail = "ya autorizado en el ledger: no se reenvió"
	p.progress(res.File, StepReplay)
	if len(att.data) > 0 {
		if entry.TrackID != "" {
			p.uploadAttachments(ctx, res, entry.ID, entry.TrackID, att, deleteOnSuccess)
		} else {
			res.Warnings = append(res.Warnings, "adjuntos no cargados: trackId no disponible en el ledger")
		}
	}
	if entry.URLPDF != "" {
		p.attachPDF(ctx, res, entry.SHA256, entry.ID, res.File, entry.URLPDF)
		if res.PDF != "" && p.store != nil {
			if err := p.store.MarkPDFDownloaded(entry.ID, res.File, res.PDF, p.now()); err != nil {
				p.log.Warn("sqlite no actualizado", "error", err)
			}
		}
	}
	p.progress(res.File, StepArchive)
	if _, err := fsx.Move(path, p.cfg.ProcessedDirectory); err != nil {
		res.Detail += "; XML no movido: " + err.Error()
	}
	p.log.Info("replay desde ledger", "id", entry.ID, "archivo", res.File,
		"status", entry.StatusMessage)
	return finish()
}

func (p *Processor) handleEmitError(ctx context.Context, path, sum string, res *Result, finish func() Result, err error) Result {
	res.Status = StatusFailed
	res.Detail = err.Error()

	var be *api.BusinessError
	if errors.As(err, &be) {
		res.AuthFailure = false
		p.recordFailure(path, sum, failureArtifact{
			Kind: "rejected", File: res.File, Hash: sum, When: p.now(),
			HTTPStatus: be.StatusCode, ReasonMessage: be.ReasonMessage,
			StatusMessage: be.StatusMessage, Reason: be.Reason,
			Messages: be.Messages, Body: be.Body,
		}, "_error.json")
		if p.led != nil {
			_ = p.led.Append(ledger.Entry{SHA256: sum, State: ledger.StateRejected, File: res.File, Detail: be.Message()})
		}
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusFalloDefinitivo,
			Substatus: "rejected",
			LastError: be.Message(),
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:     sum,
			FileName:   res.File,
			ErrorKind:  "business",
			HTTPStatus: be.StatusCode,
			Message:    be.Message(),
			RawBody:    string(be.Body),
			Timestamp:  p.now(),
		})
		p.moveToError(path, res)
		return finish()
	}

	var ae *api.AmbiguousError
	if errors.As(err, &ae) {
		p.recordFailure(path, sum, failureArtifact{
			Kind: "ambiguous", File: res.File, Hash: sum, When: p.now(),
			HTTPStatus: ae.StatusCode, Err: ae.Error(),
			Note: "Resultado desconocido: verificar en el portal antes de reenviar. No se reintentó automáticamente.",
		}, "_ambiguous.json")
		if p.led != nil {
			_ = p.led.Append(ledger.Entry{SHA256: sum, State: ledger.StateAmbiguous, File: res.File, Detail: ae.Error()})
		}
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusFalloDefinitivo,
			Substatus: "ambiguous",
			LastError: ae.Error(),
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:     sum,
			FileName:   res.File,
			ErrorKind:  "ambiguous",
			HTTPStatus: ae.StatusCode,
			Message:    ae.Error(),
			Timestamp:  p.now(),
		})
		res.Warnings = append(res.Warnings, "CRÍTICO: resultado desconocido, verifique manualmente antes de reenviar")
		p.moveToError(path, res)
		return finish()
	}

	var authErr *auth.Error
	if errors.As(err, &authErr) {
		res.AuthFailure = true
		res.Left = true
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusPendiente,
			Substatus: "auth_error",
			LastError: err.Error(),
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:    sum,
			FileName:  res.File,
			ErrorKind: "auth",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		p.log.Error("autenticación fallida", "detalle", err.Error())
		return finish()
	}

	var ue *api.UnauthorizedError
	if errors.As(err, &ue) {
		// El emisor rechazó el token incluso tras renovarlo: no es un problema
		// del archivo, así que se queda en cola y el proceso sale con código 3.
		res.AuthFailure = true
		res.Left = true
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusPendiente,
			Substatus: "auth_error",
			LastError: err.Error(),
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:     sum,
			FileName:   res.File,
			ErrorKind:  "auth",
			HTTPStatus: 401,
			Message:    err.Error(),
			Timestamp:  p.now(),
		})
		p.log.Error("la API de emisión rechazó el token", "detalle", err.Error())
		return finish()
	}

	var re *api.RetryableError
	if errors.As(err, &re) {
		res.Left = true
		res.Detail = "reintentos agotados: " + err.Error()
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusPendiente,
			Substatus: "retryable",
			LastError: res.Detail,
			Timestamp: p.now(),
		})
		p.saveError(store.ErrorRecord{
			SHA256:     sum,
			FileName:   res.File,
			ErrorKind:  "retryable",
			HTTPStatus: re.StatusCode,
			Message:    res.Detail,
			Timestamp:  p.now(),
		})
		p.log.Warn("reintentos agotados; el archivo queda en espera", "archivo", res.File, "detalle", err.Error())
		return finish()
	}

	if ctx.Err() != nil {
		res.Left = true
		res.Detail = "cancelado: " + ctx.Err().Error()
		p.saveInvoice(store.InvoiceRecord{
			SHA256:    sum,
			FileName:  res.File,
			Status:    store.StatusPendiente,
			Substatus: "canceled",
			LastError: res.Detail,
			Timestamp: p.now(),
		})
		return finish()
	}

	// Unknown failure: keep the file so a human can look at it.
	res.Left = true
	p.saveInvoice(store.InvoiceRecord{
		SHA256:    sum,
		FileName:  res.File,
		Status:    store.StatusPendiente,
		Substatus: "unexpected",
		LastError: err.Error(),
		Timestamp: p.now(),
	})
	p.saveError(store.ErrorRecord{
		SHA256:    sum,
		FileName:  res.File,
		ErrorKind: "unexpected",
		Message:   err.Error(),
		Timestamp: p.now(),
	})
	p.log.Error("fallo inesperado", "archivo", res.File, "detalle", err.Error())
	return finish()
}

func (p *Processor) attachPDF(ctx context.Context, res *Result, sum, id, original, urlPDF string) {
	if urlPDF == "" {
		res.Warnings = append(res.Warnings, "la respuesta no incluyó urlPdf")
		return
	}
	p.progress(original, StepPDF)
	name := pdfName(id, original)
	// Un replay (o un XML que vuelve) no debe duplicar el comprobante: los
	// PDF se escriben vía rename, así que un archivo existente está completo.
	existing := filepath.Join(p.cfg.PDFOutputDirectory, name)
	if fi, err := os.Stat(existing); err == nil && fi.Size() > 0 {
		res.PDF = existing
		return
	}
	data, err := p.client.DownloadPDF(ctx, urlPDF)
	if err != nil {
		p.saveError(store.ErrorRecord{
			SHA256:    sum,
			InvoiceID: id,
			FileName:  original,
			ErrorKind: "pdf",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		res.Warnings = append(res.Warnings, "CRÍTICO: PDF no descargado, descárguelo manualmente: "+urlPDF+" ("+err.Error()+")")
		return
	}
	dst, err := fsx.WriteUnique(p.cfg.PDFOutputDirectory, name, data)
	if err != nil {
		p.saveError(store.ErrorRecord{
			SHA256:    sum,
			InvoiceID: id,
			FileName:  original,
			ErrorKind: "pdf",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		res.Warnings = append(res.Warnings, "PDF descargado pero no guardado: "+err.Error())
		return
	}
	res.PDF = dst
}

func (p *Processor) saveInvoice(rec store.InvoiceRecord) {
	if p.store == nil {
		return
	}
	if err := p.store.UpsertInvoice(rec); err != nil {
		p.log.Warn("sqlite factura no actualizada", "error", err)
	}
}

func (p *Processor) saveError(rec store.ErrorRecord) {
	if p.store == nil {
		return
	}
	if err := p.store.RecordError(rec); err != nil {
		p.log.Warn("sqlite error no registrado", "error", err)
	}
}

func (p *Processor) moveToError(path string, res *Result) {
	p.progress(res.File, StepArchive)
	dst, err := fsx.Move(path, p.cfg.ErrorDirectory)
	if err != nil {
		res.Left = true
		res.Detail += "; XML no movido a error: " + err.Error()
		return
	}
	res.Detail += "; XML en " + dst
}

// ResolveFile turns a CLI argument into a path: watch_directory first, then
// the literal path/CWD.
func (p *Processor) ResolveFile(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", errors.New("nombre de archivo vacío")
	}
	if filepath.IsAbs(name) || strings.ContainsAny(name, `/\`) {
		return name, nil
	}
	if cand := filepath.Join(p.cfg.WatchDirectory, name); fsx.Exists(cand) {
		return cand, nil
	}
	if fsx.Exists(name) {
		return name, nil
	}
	return "", fmt.Errorf("%q no existe en %s ni como ruta literal", name, p.cfg.WatchDirectory)
}

// ProcessAll processes every XML currently in watch_directory, sequentially.
func (p *Processor) ProcessAll(ctx context.Context) []Result {
	return p.ProcessEach(ctx, nil)
}

// ProcessEach is ProcessAll that also hands every result to report (when
// non-nil) as soon as it exists, so a trigger can show it live.
func (p *Processor) ProcessEach(ctx context.Context, report func(Result)) []Result {
	paths, err := fsx.ListXML(p.cfg.WatchDirectory)
	if err != nil {
		res := Result{File: "*", Status: StatusFailed, Detail: err.Error(), Left: true}
		if report != nil {
			report(res)
		}
		return []Result{res}
	}
	results := make([]Result, 0, len(paths))
	for _, path := range paths {
		if ctx.Err() != nil {
			break
		}
		res := p.Process(ctx, path)
		if report != nil {
			report(res)
		}
		results = append(results, res)
	}
	return results
}

// Validate checks config directories + XML syntax without authenticating.
func (p *Processor) Validate(path string) error {
	return p.ValidateWithAttachments(path, nil)
}

// ValidateWithAttachments validates XML syntax and, when attachments is non-empty,
// verifies <Adicionales><IncluirAdjuntos>true</IncluirAdjuntos></Adicionales> and
// that all attachment files exist in attachments_directory.
func (p *Processor) ValidateWithAttachments(path string, attachments []string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if len(attachments) == 0 {
		return ParseFe(data)
	}
	ok, err := HasIncludeAttachments(data)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("el XML no contiene <Adicionales><IncluirAdjuntos>true</IncluirAdjuntos></Adicionales>")
	}
	_, err = PrepareAttachments(p.cfg.AttachmentsDirectory, attachments)
	return err
}

func (p *Processor) uploadAttachments(ctx context.Context, res *Result, id, trackID string, att attachmentPayload, deleteOnSuccess bool) {
	p.progress(res.File, StepAttachments)
	uploadName := att.filename
	if att.isZip {
		uploadName = artifactName(id) + "_adjuntos.zip"
	}
	resp, err := p.client.UploadAttachments(ctx, trackID, uploadName, att.data, true)
	if err != nil {
		res.Warnings = append(res.Warnings, "adjuntos no cargados: "+err.Error())
		p.log.Warn("cargue de adjuntos fallido", "id", id, "track_id", trackID, "error", err)
		return
	}
	res.AttachmentsUploaded = true
	if _, err := p.writeJSON(p.cfg.LogsDirectory, artifactName(id)+"_adjuntos_response.json", resp.Raw); err != nil {
		res.Warnings = append(res.Warnings, "respuesta de adjuntos no guardada: "+err.Error())
	}
	if deleteOnSuccess {
		for _, src := range att.sourcePaths {
			if err := os.Remove(src); err != nil {
				res.Warnings = append(res.Warnings, fmt.Sprintf("no se pudo eliminar adjunto %s: %v", filepath.Base(src), err))
			}
		}
	}
	p.log.Info("adjuntos cargados", "id", id, "track_id", trackID, "archivo", uploadName)
}

type failureArtifact struct {
	Kind          string          `json:"kind"`
	File          string          `json:"file"`
	Hash          string          `json:"sha256"`
	When          time.Time       `json:"timestamp"`
	HTTPStatus    int             `json:"http_status,omitempty"`
	ReasonMessage string          `json:"reasonMessage,omitempty"`
	StatusMessage string          `json:"statusMessage,omitempty"`
	Reason        string          `json:"reason,omitempty"`
	Messages      []api.Message   `json:"messages,omitempty"`
	Body          json.RawMessage `json:"body,omitempty"`
	Err           string          `json:"error,omitempty"`
	Note          string          `json:"note,omitempty"`
}

func (p *Processor) recordFailure(path, sum string, art failureArtifact, suffix string) {
	if _, err := p.writeJSON(p.cfg.LogsDirectory, artifactName(strings.TrimSuffix(filepath.Base(path), filepath.Ext(path)))+suffix, art); err != nil {
		p.log.Error("no se pudo escribir el artefacto de error", "archivo", path, "detalle", err.Error())
	}
}

func (p *Processor) writeJSON(dir, name string, v any) (string, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return fsx.WriteUnique(dir, name, append(data, '\n'))
}

func artifactName(base string) string { return fsx.SafeName(base) }

// pdfName is the single source of truth for the comprobante filename:
// {id}_{nombre-del-xml}.pdf.
func pdfName(id, original string) string {
	return fsx.SafeName(id) + "_" + fsx.SafeName(strings.TrimSuffix(original, filepath.Ext(original))) + ".pdf"
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
