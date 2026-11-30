package processor

import (
	"os"
	"path/filepath"
	"time"

	"novuai-einvoice/internal/fsx"
	"novuai-einvoice/internal/ledger"
)

// CandidateState tells an operator whether a file in watch_directory should be
// sent. It is derived from the same evidence the engine uses (sha256 ledger +
// XML validation), so it never disagrees with what Process would do.
type CandidateState string

const (
	CandidateReady      CandidateState = "ready"
	CandidateEmpty      CandidateState = "empty"
	CandidateUnreadable CandidateState = "unreadable"
	CandidateAuthorized CandidateState = "authorized"
	CandidateRejected   CandidateState = "rejected"
	CandidateAmbiguous  CandidateState = "ambiguous"
	CandidateInvalid    CandidateState = "invalid"
)

// Sendable reports whether sending the candidate is expected to emit something.
func (s CandidateState) Sendable() bool { return s == CandidateReady }

// Candidate is one XML found in watch_directory.
type Candidate struct {
	File  string
	Path  string
	Size  int64
	Mod   time.Time
	State CandidateState
	Note  string
}

// Candidates lists watch_directory without mutating anything: no auth, no POST,
// no moves, no ledger writes.
func (p *Processor) Candidates() ([]Candidate, error) {
	paths, err := fsx.ListXML(p.cfg.WatchDirectory)
	if err != nil {
		return nil, err
	}
	out := make([]Candidate, 0, len(paths))
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil {
			continue // desapareció entre el listado y el stat
		}
		c := Candidate{
			File: filepath.Base(path),
			Path: path,
			Size: fi.Size(),
			Mod:  fi.ModTime(),
		}
		if fi.Size() == 0 {
			c.State = CandidateEmpty
			c.Note = "tamaño 0: el ERP puede estar escribiendo"
			out = append(out, c)
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			c.State = CandidateUnreadable
			c.Note = err.Error()
			out = append(out, c)
			continue
		}
		c.State = p.stateFor(hash(data))
		if c.State == "" {
			if err := ParseFe(data); err != nil {
				c.State = CandidateInvalid
				c.Note = err.Error()
			} else {
				c.State = CandidateReady
				c.Note = "XML bien formado con raíz <Fe>"
			}
		}
		out = append(out, c)
	}
	return out, nil
}

func (p *Processor) stateFor(sum string) CandidateState {
	if p.led == nil {
		return ""
	}
	entry, ok := p.led.Get(sum)
	if !ok {
		return ""
	}
	switch entry.State {
	case ledger.StateAuthorized:
		return CandidateAuthorized
	case ledger.StateAmbiguous:
		return CandidateAmbiguous
	case ledger.StateRejected:
		return CandidateRejected
	default:
		return ""
	}
}
