package cli

import (
	"fmt"
	"io"
	"sync"
	"time"

	"novuai-einvoice/internal/processor"
)

// clearLine returns the cursor to column 0 and erases the line (ANSI EL).
const clearLine = "\r\x1b[K"

// spinnerTick is also the grace period before the first frame: an operation
// that ends sooner leaves no trace, so fast commands do not flicker.
const spinnerTick = 100 * time.Millisecond

var spinnerFrames = []string{"⠋", "⠙", "⠹", "⠸", "⠼", "⠴", "⠦", "⠧", "⠇", "⠏"}

// spinner draws one live line ("⠋ Enviando la factura… 3s  factura.xml") while
// the program works and erases it on halt, so whatever is printed afterwards
// starts on a clean row. It exists only on a real terminal: piped output and
// log files never see it. A nil *spinner is valid and does nothing, so call
// sites never branch on the terminal type.
type spinner struct {
	w  io.Writer
	st *styler

	mu    sync.Mutex
	file  string
	label string
	since time.Time
	frame int
	drawn bool
	quit  chan struct{}
	done  chan struct{}
}

// newSpinner returns nil when w is not a decorated terminal.
func newSpinner(w io.Writer) *spinner {
	st := newStyler(w)
	if !st.enabled {
		return nil
	}
	return &spinner{w: w, st: st}
}

// status shows a free-text activity ("Buscando facturas en ./in").
func (s *spinner) status(label string) {
	s.show("", label)
}

// progress is the processor.Deps.Progress callback.
func (s *spinner) progress(file string, step processor.Step) {
	if step == processor.StepDone {
		s.halt()
		return
	}
	s.show(file, stepLabel(step))
}

// hook adapts progress for processor.Deps without a nil func on a nil spinner.
func (s *spinner) hook() func(string, processor.Step) {
	if s == nil {
		return nil
	}
	return s.progress
}

func (s *spinner) show(file, label string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.file, s.label, s.since = file, label, time.Now()
	if s.quit == nil {
		s.quit, s.done = make(chan struct{}), make(chan struct{})
		go s.loop(s.quit, s.done)
	}
}

func (s *spinner) loop(quit, done chan struct{}) {
	defer close(done)
	t := time.NewTicker(spinnerTick)
	defer t.Stop()
	for {
		select {
		case <-quit:
			return
		case <-t.C:
			s.mu.Lock()
			s.frame++
			s.drawLocked()
			s.mu.Unlock()
		}
	}
}

// halt stops the animation and erases its line. Safe to call when idle.
func (s *spinner) halt() {
	if s == nil {
		return
	}
	s.mu.Lock()
	quit, done := s.quit, s.done
	s.quit, s.done = nil, nil
	s.mu.Unlock()
	if quit == nil {
		return
	}
	close(quit)
	<-done
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.drawn {
		io.WriteString(s.w, clearLine)
		s.drawn = false
	}
}

func (s *spinner) drawLocked() {
	line := clearLine + s.st.cyan(spinnerFrames[s.frame%len(spinnerFrames)]) + " " + s.st.bold(s.label+"…")
	if d := time.Since(s.since); d >= time.Second {
		line += " " + s.st.dim(elapsed(d))
	}
	// One terminal row only: a wrapped line could not be erased with EL.
	if s.file != "" {
		line += "  " + s.st.dim(truncate(s.file, 30))
	}
	io.WriteString(s.w, line)
	s.drawn = true
}

// stepLabel is the operator-facing wording: what is happening, no jargon.
func stepLabel(step processor.Step) string {
	switch step {
	case processor.StepCheck:
		return "Revisando el archivo"
	case processor.StepValidate:
		return "Validando el contenido de la factura"
	case processor.StepReplay:
		return "Factura ya autorizada: completando sin reenviar"
	case processor.StepSend:
		return "Enviando la factura y esperando la autorización"
	case processor.StepRecord:
		return "Guardando el registro de la autorización"
	case processor.StepAttachments:
		return "Cargando los adjuntos"
	case processor.StepPDF:
		return "Descargando el PDF de la factura"
	case processor.StepArchive:
		return "Moviendo el archivo a su carpeta final"
	default:
		return "Procesando"
	}
}

// elapsed renders 7s, 3m05s or 2h04m.
func elapsed(d time.Duration) string {
	sec := int(d.Seconds())
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm%02ds", sec/60, sec%60)
	default:
		return fmt.Sprintf("%dh%02dm", sec/3600, sec%3600/60)
	}
}

func truncate(text string, max int) string {
	r := []rune(text)
	if len(r) <= max {
		return text
	}
	return string(r[:max-1]) + "…"
}
