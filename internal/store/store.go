// Package store persists operational audit records (invoices, logs, errors)
// in a local SQLite database alongside the existing file artifacts and ledger.
package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"novuai-einvoice/internal/ledger"
)

// InvoiceStatus is the high-level state stored in the invoices table.
type InvoiceStatus string

const (
	StatusEnviado         InvoiceStatus = "enviado"
	StatusPendiente       InvoiceStatus = "pendiente"
	StatusFalloDefinitivo InvoiceStatus = "fallo_definitivo"
)

// InvoiceRecord represents one row in the invoices table.
type InvoiceRecord struct {
	SHA256        string
	InvoiceID     string
	FileName      string
	CUFE          string
	TrackID       string
	Status        InvoiceStatus
	Substatus     string
	StatusMessage string
	PDFDownloaded bool
	PDFPath       string
	URLPDF        string
	LastError     string
	Timestamp     time.Time
}

// ErrorRecord represents one row in the errors table.
type ErrorRecord struct {
	SHA256     string
	InvoiceID  string
	FileName   string
	ErrorKind  string
	HTTPStatus int
	Message    string
	RawBody    string
	Timestamp  time.Time
}

// Store wraps the SQLite connection used for audit persistence.
type Store struct {
	db   *sql.DB
	path string
}

const schema = `
CREATE TABLE IF NOT EXISTS invoices (
	sha256         TEXT PRIMARY KEY,
	invoice_id     TEXT NOT NULL DEFAULT '',
	file_name      TEXT NOT NULL,
	cufe           TEXT NOT NULL DEFAULT '',
	track_id       TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL,
	substatus      TEXT NOT NULL DEFAULT '',
	status_message TEXT NOT NULL DEFAULT '',
	pdf_downloaded INTEGER NOT NULL DEFAULT 0,
	pdf_path       TEXT NOT NULL DEFAULT '',
	url_pdf        TEXT NOT NULL DEFAULT '',
	attempts       INTEGER NOT NULL DEFAULT 1,
	last_error     TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL,
	updated_at     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_invoices_status ON invoices(status);
CREATE INDEX IF NOT EXISTS idx_invoices_invoice_id ON invoices(invoice_id);

CREATE TABLE IF NOT EXISTS logs (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	level      TEXT NOT NULL,
	message    TEXT NOT NULL,
	attrs_json TEXT NOT NULL DEFAULT '{}',
	created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_logs_created_at ON logs(created_at);
CREATE INDEX IF NOT EXISTS idx_logs_level ON logs(level);

CREATE TABLE IF NOT EXISTS errors (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	sha256      TEXT NOT NULL DEFAULT '',
	invoice_id  TEXT NOT NULL DEFAULT '',
	file_name   TEXT NOT NULL DEFAULT '',
	error_kind  TEXT NOT NULL,
	http_status INTEGER NOT NULL DEFAULT 0,
	message     TEXT NOT NULL,
	raw_body    TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_errors_sha256 ON errors(sha256);
CREATE INDEX IF NOT EXISTS idx_errors_created_at ON errors(created_at);
`

// Open initializes the SQLite database at path and ensures the schema exists.
func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("store mkdir: %w", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("store open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA busy_timeout=5000;",
		"PRAGMA synchronous=NORMAL;",
	} {
		if _, err := db.Exec(pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("store pragma %q: %w", pragma, err)
		}
	}
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store schema: %w", err)
	}
	return &Store{db: db, path: path}, nil
}

// Close closes the underlying SQLite connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB exposes the underlying *sql.DB for read-only verification in tests.
func (s *Store) DB() *sql.DB {
	if s == nil {
		return nil
	}
	return s.db
}

// UpsertInvoice inserts or updates an invoice row keyed by sha256.
func (s *Store) UpsertInvoice(rec InvoiceRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	ts := formatTime(rec.Timestamp)
	pdfDL := 0
	if rec.PDFDownloaded {
		pdfDL = 1
	}
	_, err := s.db.Exec(`
		INSERT INTO invoices (
			sha256, invoice_id, file_name, cufe, track_id,
			status, substatus, status_message, pdf_downloaded, pdf_path,
			url_pdf, attempts, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
		ON CONFLICT(sha256) DO UPDATE SET
			invoice_id     = CASE WHEN excluded.invoice_id != '' THEN excluded.invoice_id ELSE invoices.invoice_id END,
			file_name      = excluded.file_name,
			cufe           = CASE WHEN excluded.cufe != '' THEN excluded.cufe ELSE invoices.cufe END,
			track_id       = CASE WHEN excluded.track_id != '' THEN excluded.track_id ELSE invoices.track_id END,
			status         = excluded.status,
			substatus      = excluded.substatus,
			status_message = CASE WHEN excluded.status_message != '' THEN excluded.status_message ELSE invoices.status_message END,
			pdf_downloaded = MAX(invoices.pdf_downloaded, excluded.pdf_downloaded),
			pdf_path       = CASE WHEN excluded.pdf_path != '' THEN excluded.pdf_path ELSE invoices.pdf_path END,
			url_pdf        = CASE WHEN excluded.url_pdf != '' THEN excluded.url_pdf ELSE invoices.url_pdf END,
			attempts       = invoices.attempts + 1,
			last_error     = excluded.last_error,
			updated_at     = excluded.updated_at
	`,
		rec.SHA256, rec.InvoiceID, rec.FileName, rec.CUFE, rec.TrackID,
		string(rec.Status), rec.Substatus, rec.StatusMessage, pdfDL, rec.PDFPath,
		rec.URLPDF, rec.LastError, ts, ts,
	)
	return err
}

// MarkPDFDownloaded updates pdf_downloaded and pdf_path for an authorised invoice.
func (s *Store) MarkPDFDownloaded(invoiceID, fileName, pdfPath string, when time.Time) error {
	if s == nil || s.db == nil || invoiceID == "" {
		return nil
	}
	_, err := s.db.Exec(`
		UPDATE invoices
		SET pdf_downloaded = 1, pdf_path = ?, updated_at = ?
		WHERE invoice_id = ? AND (? = '' OR file_name = ?)
	`, pdfPath, formatTime(when), invoiceID, fileName, fileName)
	return err
}

// RecordError appends one technical error record.
func (s *Store) RecordError(rec ErrorRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.Exec(`
		INSERT INTO errors (
			sha256, invoice_id, file_name, error_kind, http_status,
			message, raw_body, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`,
		rec.SHA256, rec.InvoiceID, rec.FileName, rec.ErrorKind, rec.HTTPStatus,
		rec.Message, rec.RawBody, formatTime(rec.Timestamp),
	)
	return err
}

// RecordLog appends one structured log record.
func (s *Store) RecordLog(level, message, attrsJSON string, when time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	if attrsJSON == "" {
		attrsJSON = "{}"
	}
	_, err := s.db.Exec(`
		INSERT INTO logs (level, message, attrs_json, created_at)
		VALUES (?, ?, ?, ?)
	`, level, message, attrsJSON, formatTime(when))
	return err
}

// BackfillLedger imports existing ledger entries idempotently on startup.
func (s *Store) BackfillLedger(entries []ledger.Entry, pdfDir string, pdfNameFn func(id, file string) string) error {
	if s == nil || s.db == nil || len(entries) == 0 {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.Prepare(`
		INSERT OR IGNORE INTO invoices (
			sha256, invoice_id, file_name, cufe, track_id,
			status, substatus, status_message, pdf_downloaded, pdf_path,
			url_pdf, attempts, last_error, created_at, updated_at
		) VALUES (?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, 1, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, e := range entries {
		status, substatus := mapLedgerState(e.State)
		pdfDL := 0
		pdfPath := ""
		if e.State == ledger.StateAuthorized && e.ID != "" && pdfDir != "" && pdfNameFn != nil {
			cand := filepath.Join(pdfDir, pdfNameFn(e.ID, e.File))
			if fi, err := os.Stat(cand); err == nil && fi.Size() > 0 {
				pdfDL = 1
				pdfPath = cand
			}
		}
		ts := formatTime(e.Updated)
		if _, err := stmt.Exec(
			e.SHA256, e.ID, e.File, e.CUFE,
			string(status), substatus, e.StatusMessage, pdfDL, pdfPath,
			e.URLPDF, e.Detail, ts, ts,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func mapLedgerState(st ledger.State) (InvoiceStatus, string) {
	switch st {
	case ledger.StateAuthorized:
		return StatusEnviado, "authorized"
	case ledger.StateAmbiguous:
		return StatusFalloDefinitivo, "ambiguous"
	case ledger.StateRejected:
		return StatusFalloDefinitivo, "rejected"
	default:
		return StatusPendiente, string(st)
	}
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	return t.UTC().Format(time.RFC3339Nano)
}
