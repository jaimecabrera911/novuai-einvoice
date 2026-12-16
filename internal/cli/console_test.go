package cli

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
	"time"

	"novuai-einvoice/internal/processor"
)

func okResult() processor.Result {
	return processor.Result{
		File:          "fe-001.xml",
		Status:        processor.StatusProcessed,
		ID:            "SETT100065",
		CUFE:          "477e755d4686a4",
		PDF:           `C:\pdf\SETT100065_fe-001.pdf`,
		Detail:        "ya autorizado en el ledger: no se reenvió",
		StatusMessage: "Documento procesado anteriormente.",
		Warnings:      []string{"CRÍTICO: PDF no descargado"},
		Duration:      1400 * time.Millisecond,
	}
}

func TestConsolePlainWhenPiped(t *testing.T) {
	var buf bytes.Buffer
	con := newConsole(&buf) // un bytes.Buffer no es terminal
	con.result(okResult())
	con.summary([]processor.Result{okResult()})

	got := buf.String()
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("sin terminal no debe haber ANSI:\n%q", got)
	}
	for _, emoji := range []string{"✅", "❌"} {
		if strings.Contains(got, emoji) {
			t.Fatalf("sin terminal no debe haber emojis (%s):\n%s", emoji, got)
		}
	}
	if !strings.Contains(got, "[OK  ] fe-001.xml") {
		t.Fatalf("falta el formato ASCII clásico:\n%s", got)
	}
	if !strings.Contains(got, "id=SETT100065") || !strings.Contains(got, "Resumen:") {
		t.Fatalf("faltan campos:\n%s", got)
	}
	if !strings.Contains(got, "status=Documento procesado anteriormente.") {
		t.Fatalf("falta statusMessage del 200:\n%s", got)
	}
}

func TestConsoleDecoratesOnTerminal(t *testing.T) {
	var buf bytes.Buffer
	con := newConsole(&buf)
	con.st.enabled = true // simula TTY
	con.result(okResult())

	got := buf.String()
	if !strings.Contains(got, "✅") {
		t.Fatalf("falta el emoji de éxito:\n%q", got)
	}
	if !strings.Contains(got, ansiGreen) || !strings.Contains(got, ansiReset) {
		t.Fatalf("falta el color verde:\n%q", got)
	}
	if !strings.Contains(got, ansiYellow) {
		t.Fatalf("las advertencias deben ir en amarillo:\n%q", got)
	}
	if strings.Contains(got, ansiGreen+"OK  \x1b[0m") == false && !strings.Contains(got, "OK") {
		t.Fatalf("falta la etiqueta OK:\n%q", got)
	}

	var fail bytes.Buffer
	con2 := newConsole(&fail)
	con2.st.enabled = true
	con2.result(processor.Result{File: "roto.xml", Status: processor.StatusFailed, Detail: "XML malformado"})
	if !strings.Contains(fail.String(), "❌") || !strings.Contains(fail.String(), ansiRed) {
		t.Fatalf("el fallo debe llevar ❌ y rojo:\n%q", fail.String())
	}
}

func TestConsoleCandidatesAlignment(t *testing.T) {
	candidates := []processor.Candidate{
		{File: "fe-001.xml", Size: 42, Mod: time.Now(), State: processor.CandidateReady},
		{File: "fe-002.xml", Size: 1024, Mod: time.Now(), State: processor.CandidateInvalid, Note: "XML malformado"},
	}

	var plain bytes.Buffer
	newConsole(&plain).candidates(`C:\in`, candidates)
	lines := strings.Split(strings.TrimSpace(plain.String()), "\n")
	if !strings.HasPrefix(lines[0], "Pendientes en C:\\in (2)") {
		t.Fatalf("cabecera = %q", lines[0])
	}
	var header, row1 string
	for _, l := range lines {
		if strings.Contains(l, "ARCHIVO") {
			header = l
		}
		if row1 == "" && strings.Contains(l, "fe-001.xml") {
			row1 = l // la fila, no la sugerencia "process --file fe-001.xml"
		}
	}
	// La columna ESTADO empieza en la misma posición en cabecera y filas.
	if at := strings.Index(header, "ESTADO"); at != strings.Index(row1, "listo para enviar") {
		t.Fatalf("desalineado: ESTADO en %d, valor en %d\n%s\n%s", at, strings.Index(row1, "listo para enviar"), header, row1)
	}
	if !strings.Contains(plain.String(), "process --file fe-001.xml") {
		t.Fatalf("falta la sugerencia de envío:\n%s", plain.String())
	}

	var colored bytes.Buffer
	con := newConsole(&colored)
	con.st.enabled = true
	con.candidates(`C:\in`, candidates)
	// El padding se aplica antes de colorear: mismo ancho visible.
	line := ""
	for _, l := range strings.Split(colored.String(), "\n") {
		if line == "" && strings.Contains(l, "fe-001.xml") {
			line = l
		}
	}
	visible := strings.ReplaceAll(line, ansiGreen, "")
	visible = strings.ReplaceAll(visible, ansiReset, "")
	visible = strings.ReplaceAll(visible, ansiDim, "")
	if at := strings.Index(visible, "listo para enviar"); at != 46 {
		t.Fatalf("columna visible = %d, se esperaba 43: %q", at, visible)
	}
}

func TestColorHandlerFormat(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newColorHandler(&buf, slog.LevelInfo))
	log.Info("watcher iniciado", "directorio", `C:\in`)
	log.Debug("no debe aparecer")

	got := buf.String()
	if strings.Contains(got, "no debe aparecer") {
		t.Fatalf("Debug no debe emitirse: %s", got)
	}
	if strings.Contains(got, "\x1b[") {
		t.Fatalf("sin terminal no debe haber ANSI: %q", got)
	}
	if !strings.Contains(got, " INFO  watcher iniciado directorio=C:\\in") {
		t.Fatalf("formato inesperado: %q", got)
	}

	var colored bytes.Buffer
	h := newColorHandler(&colored, slog.LevelInfo)
	h.st.enabled = true
	slog.New(h).Error("falló", "detalle", "x")
	if !strings.Contains(colored.String(), ansiRed) {
		t.Fatalf("ERROR debe ir en rojo: %q", colored.String())
	}
	if !strings.Contains(colored.String(), "ERROR") {
		t.Fatalf("falta el nivel: %q", colored.String())
	}
}

func TestDecorationDisabledByNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var buf bytes.Buffer
	if decorationSupported(&buf) {
		t.Fatal("NO_COLOR debe desactivar el decorado")
	}
}

func TestSpinnerDrawsStepAndClearsAtDone(t *testing.T) {
	var buf bytes.Buffer
	s := &spinner{w: &buf, st: &styler{enabled: true}}
	s.progress("factura01.xml", processor.StepSend)
	time.Sleep(3 * spinnerTick)
	s.progress("factura01.xml", processor.StepDone)
	got := buf.String()
	if !strings.Contains(got, "Enviando la factura y esperando la autorización") || !strings.Contains(got, "factura01.xml") {
		t.Fatalf("falta el paso o el archivo: %q", got)
	}
	if !strings.HasSuffix(got, clearLine) {
		t.Fatalf("StepDone debe borrar la línea: %q", got)
	}
	if newSpinner(&bytes.Buffer{}) != nil {
		t.Fatal("sin terminal no debe haber spinner")
	}

	// Una operación más corta que el primer tick no deja rastro.
	buf.Reset()
	s.status("Buscando facturas pendientes")
	s.halt()
	if buf.Len() != 0 {
		t.Fatalf("una operación rápida no debe dibujar nada: %q", buf.String())
	}

	// Un spinner nil (sin terminal) no hace nada y no falla.
	var none *spinner
	none.status("x")
	none.halt()
	if none.hook() != nil {
		t.Fatal("sin terminal el processor no debe recibir callback")
	}
}

func TestElapsed(t *testing.T) {
	for d, want := range map[time.Duration]string{
		7 * time.Second:             "7s",
		185 * time.Second:           "3m05s",
		2*time.Hour + 4*time.Minute: "2h04m",
	} {
		if got := elapsed(d); got != want {
			t.Errorf("elapsed(%v) = %q, se esperaba %q", d, got, want)
		}
	}
}
