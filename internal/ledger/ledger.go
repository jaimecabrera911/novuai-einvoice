// Package ledger is the append-only sha256 ledger that prevents re-sending an
// already authorised invoice when the XML could not be moved out of the watch
// directory.
package ledger

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// State is the outcome recorded for a document hash.
type State string

const (
	// StateAuthorized means the API accepted the document (CUFE exists).
	StateAuthorized State = "authorized"
	// StateAmbiguous means the API may have processed it; never auto-resend.
	StateAmbiguous State = "ambiguous"
	// StateRejected means the API rejected it or the XML was invalid.
	StateRejected State = "rejected"
)

// Entry is one ledger line.
type Entry struct {
	SHA256  string `json:"sha256"`
	State   State  `json:"state"`
	File    string `json:"file"`
	ID      string `json:"id,omitempty"`
	CUFE    string `json:"cufe,omitempty"`
	TrackID string `json:"track_id,omitempty"`
	URLPDF  string `json:"url_pdf,omitempty"`
	// StatusMessage is the API's 200 statusMessage, kept so a replay can show
	// what the issuer said without calling it again.
	StatusMessage string    `json:"status_message,omitempty"`
	Detail        string    `json:"detail,omitempty"`
	Updated       time.Time `json:"updated"`
}

// Ledger is a JSONL file plus an in-memory index of the last state per hash.
type Ledger struct {
	mu      sync.Mutex
	path    string
	file    *os.File
	entries map[string]Entry
}

// Open loads the existing ledger at path (tolerating corrupt lines) and opens
// it for appending.
func Open(path string) (*Ledger, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	l := &Ledger{path: path, entries: map[string]Entry{}}
	if err := l.load(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("ledger %s: %w", path, err)
	}
	l.file = f
	return l, nil
}

func (l *Ledger) load() error {
	f, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("ledger %s: %w", l.path, err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Entry
		// A truncated last line after a crash must not block startup.
		if err := json.Unmarshal(line, &e); err != nil || e.SHA256 == "" {
			continue
		}
		l.entries[e.SHA256] = e
	}
	return sc.Err()
}

// Get returns the last entry recorded for the hash.
func (l *Ledger) Get(sha string) (Entry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[sha]
	return e, ok
}

// Append writes e (fsynced) and updates the index.
func (l *Ledger) Append(e Entry) error {
	if e.SHA256 == "" {
		return fmt.Errorf("ledger: entrada sin sha256")
	}
	if e.Updated.IsZero() {
		e.Updated = time.Now().UTC()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, err := l.file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("ledger: escritura: %w", err)
	}
	if err := l.file.Sync(); err != nil {
		return fmt.Errorf("ledger: fsync: %w", err)
	}
	l.entries[e.SHA256] = e
	return nil
}

// All returns a snapshot of the last entry per hash, oldest first.
func (l *Ledger) All() []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]Entry, 0, len(l.entries))
	for _, e := range l.entries {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Updated.Equal(out[j].Updated) {
			return out[i].File < out[j].File
		}
		return out[i].Updated.Before(out[j].Updated)
	})
	return out
}

// Close closes the underlying file.
func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}
