package cli

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"novuai-einvoice/internal/processor"
)

// ANSI SGR codes. Kept local: no third-party colour dependency.
const (
	ansiReset  = "\x1b[0m"
	ansiBold   = "\x1b[1m"
	ansiDim    = "\x1b[2m"
	ansiRed    = "\x1b[31m"
	ansiGreen  = "\x1b[32m"
	ansiYellow = "\x1b[33m"
	ansiCyan   = "\x1b[36m"
)

// styler decides once whether decoration is safe for a writer.
type styler struct{ enabled bool }

func newStyler(w io.Writer) *styler { return &styler{enabled: decorationSupported(w)} }

func (s *styler) paint(code, text string) string {
	if !s.enabled || text == "" {
		return text
	}
	return code + text + ansiReset
}

func (s *styler) bold(t string) string   { return s.paint(ansiBold, t) }
func (s *styler) dim(t string) string    { return s.paint(ansiDim, t) }
func (s *styler) red(t string) string    { return s.paint(ansiRed, t) }
func (s *styler) green(t string) string  { return s.paint(ansiGreen, t) }
func (s *styler) yellow(t string) string { return s.paint(ansiYellow, t) }
func (s *styler) cyan(t string) string   { return s.paint(ansiCyan, t) }

// glyph returns the emoji on a terminal and the plain fallback otherwise.
func (s *styler) glyph(emoji, fallback string) string {
	if s.enabled {
		return emoji
	}
	return fallback
}

// decorationSupported is true only for a real terminal without NO_COLOR.
func decorationSupported(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if strings.EqualFold(os.Getenv("TERM"), "dumb") {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return terminalDecoration(f)
}

// console renders operator-facing output. One instance per command run.
type console struct {
	w  io.Writer
	st *styler
}

func newConsole(w io.Writer) *console { return &console{w: w, st: newStyler(w)} }

// result prints one processed file.
func (c *console) result(r processor.Result) {
	icon, tag, color := c.st.glyph("✅", "[OK  ]"), "OK  ", c.st.green
	if r.Status != processor.StatusProcessed {
		icon, tag, color = c.st.glyph("❌", "[FAIL]"), "FAIL", c.st.red
	}
	dur := r.Duration.Round(10 * time.Millisecond)

	var b strings.Builder
	if c.st.enabled {
		fmt.Fprintf(&b, "%s %s %-38s %6s", icon, color(tag), r.File, dur)
	} else {
		fmt.Fprintf(&b, "%s %-34s %6s", icon, r.File, dur)
	}
	if r.ID != "" {
		b.WriteString("  " + c.st.dim("id=") + c.st.cyan(r.ID))
	}
	if r.PDF != "" {
		b.WriteString("  " + c.st.dim("pdf=") + r.PDF)
	}
	if r.AttachmentsUploaded {
		b.WriteString("  " + c.st.dim("adjuntos=") + c.st.green("OK"))
	}
	if r.Detail != "" {
		b.WriteString("  " + c.st.dim("("+r.Detail+")"))
	}
	fmt.Fprintln(c.w, b.String())
	if r.StatusMessage != "" {
		fmt.Fprintf(c.w, "     %s%s\n", c.st.dim("status="), r.StatusMessage)
	}
	if r.CUFE != "" {
		fmt.Fprintf(c.w, "     %s%s\n", c.st.dim("cufe="), r.CUFE)
	}
	for _, warn := range r.Warnings {
		fmt.Fprintf(c.w, "     %s %s\n", c.st.yellow("!"), c.st.yellow(warn))
	}
}

// summary prints the batch totals.
func (c *console) summary(results []processor.Result) {
	ok, failed := 0, 0
	for _, r := range results {
		if r.Status == processor.StatusProcessed {
			ok++
			continue
		}
		failed++
	}
	fmt.Fprintf(c.w, "\n%s %s procesado(s), %s con error, %d total\n",
		c.st.bold("Resumen:"),
		c.st.green(strconv.Itoa(ok)),
		c.st.red(strconv.Itoa(failed)),
		len(results))
}

// candidates renders the `list` table.
func (c *console) candidates(dir string, candidates []processor.Candidate) {
	if len(candidates) == 0 {
		fmt.Fprintf(c.w, "No hay XML en %s\n", dir)
		return
	}
	fmt.Fprintf(c.w, "%s (%d):\n\n", c.st.bold("Pendientes en "+dir), len(candidates))
	fmt.Fprintf(c.w, "  %s %s %s %s  %s\n",
		c.st.dim(pad("#", colIndex)),
		c.st.dim(pad("ARCHIVO", colFile)),
		c.st.dim(pad("ESTADO", colState)),
		c.st.dim(fmt.Sprintf("%9s", "TAMAÑO")),
		c.st.dim("MODIFICADO"))

	var sendable []string
	for i, cand := range candidates {
		// Pad first, colour after: ANSI sequences must not count as width.
		fmt.Fprintf(c.w, "  %s %s %s %9s  %s\n",
			pad(fmt.Sprint(i+1), colIndex), pad(cand.File, colFile),
			c.stateLabel(cand.State), humanSize(cand.Size), age(cand.Mod))
		if cand.State.Sendable() {
			sendable = append(sendable, cand.File)
			continue
		}
		if cand.Note != "" {
			fmt.Fprintf(c.w, "       %s\n", c.st.dim(cand.Note))
		}
	}
	if len(sendable) == 0 {
		fmt.Fprintf(c.w, "\n%s\n", c.st.yellow("Nada enviable ahora. Descarte esos archivos o cárguelos de nuevo en "+dir))
		return
	}
	fmt.Fprintf(c.w, "\n%s  %s\n", c.st.bold(c.st.glyph("→ Enviar:", "Enviar:")),
		c.st.cyan("novu-einvoice process --file "+sendable[0]))
	if len(sendable) > 1 {
		fmt.Fprintf(c.w, "   %s\n", c.st.dim(fmt.Sprintf("novu-einvoice process --all   (%d enviables en total)", len(sendable))))
	}
}

// Column widths shared by header and rows.
const (
	colIndex = 4
	colFile  = 38
	colState = 34
)

func pad(text string, width int) string {
	if len([]rune(text)) >= width {
		return text
	}
	return text + strings.Repeat(" ", width-len([]rune(text)))
}

// stateLabel pads the plain text, then colours it, so the escape sequences
// never break column alignment.
func (c *console) stateLabel(s processor.CandidateState) string {
	text := pad(candidateLabel(s), colState)
	switch s {
	case processor.CandidateReady:
		return c.st.green(text)
	case processor.CandidateInvalid:
		return c.st.red(text)
	case processor.CandidateAuthorized:
		return c.st.yellow(c.st.bold(text))
	case processor.CandidateRejected, processor.CandidateAmbiguous:
		return c.st.yellow(text)
	default:
		return c.st.dim(text)
	}
}

// pdfLine prints one `pdf` row.
func (c *console) pdfLine(ok bool, id, target, detail string) {
	icon, color := c.st.glyph("✅", ""), c.st.green
	if !ok {
		icon, color = c.st.glyph("❌", ""), c.st.red
	}
	line := strings.TrimSpace(icon + " " + color(pad(id, 12)) + "  " + target)
	if detail != "" {
		line += "  " + c.st.dim("("+detail+")")
	}
	fmt.Fprintln(c.w, line)
}

func (c *console) dryRow(valid bool, name, detail string) {
	if valid {
		fmt.Fprintf(c.w, "%s OK        %s\n", c.st.glyph("✅", ""), name)
		return
	}
	fmt.Fprintf(c.w, "%s %s  %s  %s\n", c.st.glyph("❌", ""), c.st.red("INVÁLIDO"), name, c.st.dim(detail))
}

func candidateLabel(s processor.CandidateState) string {
	switch s {
	case processor.CandidateReady:
		return "listo para enviar"
	case processor.CandidateEmpty:
		return "vacío / en escritura"
	case processor.CandidateUnreadable:
		return "ilegible (¿en uso?)"
	case processor.CandidateAuthorized:
		return "ya autorizado: NO reenviar"
	case processor.CandidateRejected:
		return "ya rechazado con este contenido"
	case processor.CandidateAmbiguous:
		return "resultado desconocido: verificar"
	case processor.CandidateInvalid:
		return "XML inválido: no enviar"
	default:
		return string(s)
	}
}

func humanSize(n int64) string {
	const unit = 1024
	switch {
	case n < unit:
		return fmt.Sprintf("%d B", n)
	case n < unit*unit:
		return fmt.Sprintf("%.1f KB", float64(n)/unit)
	default:
		return fmt.Sprintf("%.1f MB", float64(n)/(unit*unit))
	}
}

func age(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("hace %ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("hace %dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("hace %dh", int(d.Hours()))
	default:
		return fmt.Sprintf("hace %dd", int(d.Hours()/24))
	}
}
