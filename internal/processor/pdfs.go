package processor

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"novuai-einvoice/internal/api"
	"novuai-einvoice/internal/fsx"
	"novuai-einvoice/internal/ledger"
	"novuai-einvoice/internal/store"
)

// PendingPDF is one authorised document whose comprobante is not on disk.
type PendingPDF struct {
	ID      string
	File    string
	URLPDF  string
	Target  string
	Present bool
	Expiry  time.Time
	Expired bool
}

// PendingPDFs reads the ledger: every authorised document with a urlPdf, with
// its local file state. Read-only — no auth, no POST, no moves.
func (p *Processor) PendingPDFs() []PendingPDF {
	if p.led == nil {
		return nil
	}
	entries := p.led.All()
	now := time.Now()
	out := make([]PendingPDF, 0, len(entries))
	for _, e := range entries {
		if e.State != ledger.StateAuthorized || e.URLPDF == "" {
			continue
		}
		target := filepath.Join(p.cfg.PDFOutputDirectory, pdfName(e.ID, e.File))
		expiry, expired := api.URLExpiry(e.URLPDF, now)
		out = append(out, PendingPDF{
			ID:      e.ID,
			File:    e.File,
			URLPDF:  e.URLPDF,
			Target:  target,
			Present: hasContent(target),
			Expiry:  expiry,
			Expired: expired,
		})
	}
	return out
}

// FetchPDF downloads one missing comprobante. Idempotent: an existing file is
// returned untouched, and a link past its expiry never hits the network.
func (p *Processor) FetchPDF(ctx context.Context, item PendingPDF) (string, error) {
	if hasContent(item.Target) {
		return item.Target, nil
	}
	if item.Expired {
		return "", fmt.Errorf("firma caducada (expiró %s): descargue el PDF desde el portal", item.Expiry.Format("15:04:05"))
	}
	data, err := p.client.DownloadPDF(ctx, item.URLPDF)
	if err != nil {
		p.saveError(store.ErrorRecord{
			InvoiceID: item.ID,
			FileName:  item.File,
			ErrorKind: "pdf",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		return "", err
	}
	dst, err := fsx.WriteUnique(p.cfg.PDFOutputDirectory, filepath.Base(item.Target), data)
	if err != nil {
		p.saveError(store.ErrorRecord{
			InvoiceID: item.ID,
			FileName:  item.File,
			ErrorKind: "pdf",
			Message:   err.Error(),
			Timestamp: p.now(),
		})
		return "", err
	}
	if p.store != nil {
		if err := p.store.MarkPDFDownloaded(item.ID, item.File, dst, p.now()); err != nil {
			p.log.Warn("sqlite no actualizado", "error", err)
		}
	}
	return dst, nil
}

// PDFName returns the canonical filename {id}_{nombre-del-xml}.pdf.
func PDFName(id, original string) string {
	return pdfName(id, original)
}

func hasContent(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > 0
}
