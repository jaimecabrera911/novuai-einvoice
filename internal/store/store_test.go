package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"novuai-einvoice/internal/ledger"
)

func TestOpenUpsertLogErrorAndBackfill(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "einvoice.db")
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer st.Close()

	now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)

	// Insert pending, then update to enviado; attempts must increment to 2.
	if err := st.UpsertInvoice(InvoiceRecord{
		SHA256:    "hash1",
		FileName:  "fe-001.xml",
		Status:    StatusPendiente,
		Substatus: "retryable",
		LastError: "503",
		Timestamp: now,
	}); err != nil {
		t.Fatalf("UpsertInvoice pending: %v", err)
	}
	if err := st.UpsertInvoice(InvoiceRecord{
		SHA256:        "hash1",
		InvoiceID:     "SETT100",
		FileName:      "fe-001.xml",
		CUFE:          "cufe-100",
		TrackID:       "trk-100",
		Status:        StatusEnviado,
		Substatus:     "authorized",
		StatusMessage: "Procesado Correctamente.",
		URLPDF:        "https://example/doc.pdf",
		Timestamp:     now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("UpsertInvoice enviado: %v", err)
	}
	if err := st.MarkPDFDownloaded("SETT100", "fe-001.xml", filepath.Join(dir, "SETT100_fe-001.pdf"), now.Add(2*time.Minute)); err != nil {
		t.Fatalf("MarkPDFDownloaded: %v", err)
	}

	var status, substatus, cufe, pdfPath string
	var attempts, pdfDL int
	err = st.DB().QueryRow(`SELECT status, substatus, cufe, attempts, pdf_downloaded, pdf_path FROM invoices WHERE sha256 = 'hash1'`).
		Scan(&status, &substatus, &cufe, &attempts, &pdfDL, &pdfPath)
	if err != nil {
		t.Fatalf("query invoice: %v", err)
	}
	if status != string(StatusEnviado) || substatus != "authorized" || cufe != "cufe-100" || attempts != 2 || pdfDL != 1 || pdfPath == "" {
		t.Fatalf("unexpected row: status=%q sub=%q cufe=%q attempts=%d pdfDL=%d pdfPath=%q", status, substatus, cufe, attempts, pdfDL, pdfPath)
	}

	if err := st.RecordError(ErrorRecord{
		SHA256:     "hash2",
		FileName:   "bad.xml",
		ErrorKind:  "business",
		HTTPStatus: 200,
		Message:    "NIT inválido",
		RawBody:    `{"succeeded":false}`,
		Timestamp:  now,
	}); err != nil {
		t.Fatalf("RecordError: %v", err)
	}
	if err := st.RecordLog("INFO", "documento autorizado", `{"id":"SETT100"}`, now); err != nil {
		t.Fatalf("RecordLog: %v", err)
	}

	var errCount, logCount int
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM errors`).Scan(&errCount)
	_ = st.DB().QueryRow(`SELECT COUNT(*) FROM logs`).Scan(&logCount)
	if errCount != 1 || logCount != 1 {
		t.Fatalf("counts: errors=%d logs=%d", errCount, logCount)
	}

	// Backfill: hash1 already exists (ignored), hash3 is new (inserted with pdf_downloaded=1).
	pdfDir := filepath.Join(dir, "pdf")
	_ = os.MkdirAll(pdfDir, 0o755)
	_ = os.WriteFile(filepath.Join(pdfDir, "SETT300_fe-003.pdf"), []byte("%PDF"), 0o644)

	entries := []ledger.Entry{
		{SHA256: "hash1", State: ledger.StateAuthorized, File: "fe-001.xml", ID: "SETT100", Updated: now},
		{SHA256: "hash3", State: ledger.StateAuthorized, File: "fe-003.xml", ID: "SETT300", CUFE: "cufe-300", Updated: now},
		{SHA256: "hash4", State: ledger.StateAmbiguous, File: "fe-004.xml", Detail: "timeout", Updated: now},
	}
	if err := st.BackfillLedger(entries, pdfDir, func(id, file string) string {
		return id + "_fe-003.pdf"
	}); err != nil {
		t.Fatalf("BackfillLedger: %v", err)
	}

	var st3, st4 string
	var dl3 int
	_ = st.DB().QueryRow(`SELECT status, pdf_downloaded FROM invoices WHERE sha256 = 'hash3'`).Scan(&st3, &dl3)
	_ = st.DB().QueryRow(`SELECT status FROM invoices WHERE sha256 = 'hash4'`).Scan(&st4)
	if st3 != string(StatusEnviado) || dl3 != 1 || st4 != string(StatusFalloDefinitivo) {
		t.Fatalf("backfill mismatch: st3=%q dl3=%d st4=%q", st3, dl3, st4)
	}
}
