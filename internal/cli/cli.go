// Package cli is the trigger layer for the command mode plus process wiring.
package cli

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"novuai-einvoice/internal/api"
	"novuai-einvoice/internal/auth"
	"novuai-einvoice/internal/config"
	"novuai-einvoice/internal/fsx"
	"novuai-einvoice/internal/ledger"
	"novuai-einvoice/internal/processor"
	"novuai-einvoice/internal/store"
	"novuai-einvoice/internal/watcher"
)

// Exit codes (stable contract for Task Scheduler / CI).
const (
	ExitOK      = 0
	ExitFailure = 1 // at least one file failed
	ExitUsage   = 2 // bad flags or invalid configuration
	ExitAuth    = 3 // authentication cannot be recovered
)

const usage = `novu-einvoice — procesamiento de facturación electrónica (DIAN)

Uso:
  novu-einvoice [--config config.json] [comando] [flags]

Comandos:
  start                     Arranca según execution.mode (--mode lo sobreescribe)
  process --file <xml>         Envía un archivo y termina (-f)
  process -f <xml> -a "..." [-d] Envía XML y adjuntos (-d los elimina si se envían)
  process --all                Procesa todos los XML de watch_directory y termina
  process --all --dry-run   Valida configuración y XML; no autentica ni envía
  list                      Muestra los XML pendientes y cuál enviar (--names)
  pdf --pending             Descarga los PDFs que faltan según el ledger (--id <ID>)
  interactive               Sesión interactiva (Enter, nº, nombre, r, q)
  install / --install       Crea config.json (si falta), directorios, ledger y BD SQLite
  help                      Esta ayuda

Sin comando: watcher si execution.mode=watcher, interactivo si mode=command.

Variables de entorno: NOVU_CONFIG, NOVU_CLIENT_ID, NOVU_CLIENT_SECRET,
NOVU_API_KEY, NOVU_SAAS_TENANT_ID, NOVU_MODE (ganan sobre config.json).

Códigos de salida: 0 OK · 1 fallo de archivo · 2 configuración/uso · 3 autenticación.
`

// Run executes the CLI and returns the process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	cfgPath, rest, err := splitGlobal(args)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n\n%s", err, usage)
		return ExitUsage
	}
	if cfgPath == "" {
		cfgPath = os.Getenv(config.EnvConfigPath)
	}
	if cfgPath == "" {
		cfgPath = "config.json"
	}

	cmd, rest := "", rest
	if len(rest) > 0 {
		cmd, rest = rest[0], rest[1:]
	}
	if cmd == "help" || cmd == "-h" || cmd == "--help" || cmd == "-help" {
		fmt.Fprint(stdout, usage)
		return ExitOK
	}
	if cmd == "install" || cmd == "--install" || cmd == "-install" {
		return runInstall(cfgPath, rest, stdout, stderr)
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR de configuración: %v\n", err)
		return ExitUsage
	}
	for _, dir := range cfg.Directories() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(stderr, "ERROR creando el directorio %s: %v\n", dir, err)
			return ExitUsage
		}
	}

	spin := newSpinner(stdout)
	spin.status("Preparando el sistema")
	led, err := ledger.Open(filepath.Join(cfg.LogsDirectory, "ledger.jsonl"))
	if err != nil {
		spin.halt()
		fmt.Fprintf(stderr, "ERROR abriendo el ledger: %v\n", err)
		return ExitUsage
	}
	defer led.Close()

	st, err := store.Open(cfg.DatabasePath)
	if err != nil {
		spin.halt()
		fmt.Fprintf(stderr, "ADVERTENCIA: no se pudo abrir SQLite (%s): %v\n", cfg.DatabasePath, err)
	} else {
		defer st.Close()
		if err := st.BackfillLedger(led.All(), cfg.PDFOutputDirectory, processor.PDFName); err != nil {
			spin.halt()
			fmt.Fprintf(stderr, "ADVERTENCIA: backfill SQLite: %v\n", err)
		}
	}
	spin.halt()
	log := slog.New(newSQLiteLogHandler(newColorHandler(stderr, slog.LevelInfo), st))

	tokens := auth.New(auth.Config{
		AuthURL:      cfg.AuthURL,
		Policy:       cfg.Policy,
		SaaSTenantID: cfg.SaaSTenantID,
		APIKey:       cfg.APIKey,
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Scope:        cfg.Scope,
	}, &http.Client{Timeout: cfg.Timeout()}, nil)
	client := api.New(api.Config{
		BaseURL:        cfg.EmissionBaseURL,
		AttachmentsURL: cfg.ResolvedAttachmentsURL(),
		NIT:            cfg.NIT,
		Configuracion:  cfg.Configuracion,
		MaxRetries:     cfg.MaxRetries,
		Timeout:        cfg.Timeout(),
		PDFWait:        cfg.PDFWait(),
	}, tokens)
	proc := processor.New(processor.Deps{
		Config:   cfg,
		Client:   client,
		Ledger:   led,
		Store:    st,
		Log:      log,
		Progress: spin.hook(),
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	switch cmd {
	case "":
		if cfg.Execution.Mode == config.ModeWatcher {
			return runWatcher(ctx, cfg, proc, spin, stdout, stderr, log)
		}
		fmt.Fprintln(stdout, "modo command: sesión interactiva (q o Ctrl+C para salir)")
		return runInteractive(ctx, cfg, proc, spin, os.Stdin, stdout, stderr, log)
	case "start":
		return runStart(ctx, cfg, proc, spin, rest, stdout, stderr, log)
	case "process":
		return runProcess(ctx, cfg, proc, spin, rest, stdout, stderr, log)
	case "list":
		return runList(cfg, proc, spin, rest, stdout, stderr)
	case "pdf":
		return runPDF(ctx, proc, spin, rest, stdout, stderr)
	case "interactive":
		if len(rest) > 0 {
			fmt.Fprintf(stderr, "ERROR: interactive no acepta argumentos (%q)\n", rest[0])
			return ExitUsage
		}
		return runInteractive(ctx, cfg, proc, spin, os.Stdin, stdout, stderr, log)
	default:
		fmt.Fprintf(stderr, "ERROR: comando desconocido %q\n\n%s", cmd, usage)
		return ExitUsage
	}
}

func runStart(ctx context.Context, cfg *config.Config, proc *processor.Processor, spin *spinner, args []string, stdout, stderr io.Writer, log *slog.Logger) int {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(stderr)
	mode := fs.String("mode", "", "watcher|command")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: argumento inesperado %q\n", fs.Arg(0))
		return ExitUsage
	}
	m := cfg.Execution.Mode
	if *mode != "" {
		m = config.Mode(strings.TrimSpace(*mode))
	}
	switch m {
	case config.ModeWatcher:
		return runWatcher(ctx, cfg, proc, spin, stdout, stderr, log)
	case config.ModeCommand:
		fmt.Fprintln(stdout, "modo command: sesión interactiva (q o Ctrl+C para salir)")
		return runInteractive(ctx, cfg, proc, spin, os.Stdin, stdout, stderr, log)
	default:
		fmt.Fprintf(stderr, "ERROR: modo inválido %q (use watcher o command)\n", m)
		return ExitUsage
	}
}

func runProcess(ctx context.Context, cfg *config.Config, proc *processor.Processor, spin *spinner, args []string, stdout, stderr io.Writer, log *slog.Logger) int {
	fs := flag.NewFlagSet("process", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var file, adjRaw string
	var deleteAdj bool
	fs.StringVar(&file, "file", "", "XML a enviar (nombre en watch_directory o ruta)")
	fs.StringVar(&file, "f", "", "alias de --file")
	fs.StringVar(&adjRaw, "adjuntos", "", "lista de adjuntos separados por coma (en attachments_directory)")
	fs.StringVar(&adjRaw, "a", "", "alias de --adjuntos")
	fs.BoolVar(&deleteAdj, "d", false, "eliminar adjuntos tras envío exitoso")
	fs.BoolVar(&deleteAdj, "eliminar-adjuntos", false, "alias de -d")
	all := fs.Bool("all", false, "procesar todos los XML presentes")
	dry := fs.Bool("dry-run", false, "validar sin autenticar ni enviar")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: argumento inesperado %q\n", fs.Arg(0))
		return ExitUsage
	}
	if file != "" && *all {
		fmt.Fprintln(stderr, "ERROR: --file y --all son excluyentes")
		return ExitUsage
	}
	if file == "" && !*all {
		fmt.Fprintln(stderr, "ERROR: indique --file <xml> o --all")
		return ExitUsage
	}
	attachments, err := processor.ParseAttachmentList(adjRaw)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return ExitUsage
	}
	if len(attachments) > 0 && *all {
		fmt.Fprintln(stderr, "ERROR: -a/--adjuntos solo puede usarse con -f/--file")
		return ExitUsage
	}
	if deleteAdj && len(attachments) == 0 {
		fmt.Fprintln(stderr, "ERROR: -d requiere -a/--adjuntos")
		return ExitUsage
	}
	if *dry {
		return runDry(cfg, proc, spin, file, attachments, stdout, stderr)
	}
	if file != "" {
		path, err := proc.ResolveFile(file)
		if err != nil {
			// Via slog: it reaches stderr and the SQLite logs table.
			log.Error("archivo no encontrado", "archivo", file, "detalle", err.Error())
			return ExitFailure
		}
		res := proc.ProcessWithOptions(ctx, path, processor.ProcessOptions{
			Attachments:       attachments,
			DeleteAttachments: deleteAdj,
		})
		newConsole(stdout).result(res)
		return exitFor(res)
	}
	con := newConsole(stdout)
	spin.status("Buscando facturas pendientes")
	results := proc.ProcessEach(ctx, func(r processor.Result) { spin.halt(); con.result(r) })
	spin.halt()
	con.summary(results)
	return exitFor(results...)
}

func runDry(cfg *config.Config, proc *processor.Processor, spin *spinner, file string, attachments []string, stdout, stderr io.Writer) int {
	var paths []string
	if file != "" {
		path, err := proc.ResolveFile(file)
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return ExitFailure
		}
		paths = []string{path}
	} else {
		spin.status("Buscando facturas pendientes")
		found, err := fsx.ListXML(cfg.WatchDirectory)
		spin.halt()
		if err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return ExitFailure
		}
		paths = found
	}
	con := newConsole(stdout)
	invalid := 0
	for _, path := range paths {
		spin.show(filepath.Base(path), "Validando el contenido de la factura")
		err := proc.ValidateWithAttachments(path, attachments)
		spin.halt()
		if err != nil {
			con.dryRow(false, filepath.Base(path), err.Error())
			invalid++
			continue
		}
		con.dryRow(true, filepath.Base(path), "")
	}
	fmt.Fprintf(stdout, "dry-run: %d archivo(s), %d inválido(s); no se autenticó ni se envió nada\n", len(paths), invalid)
	if invalid > 0 {
		return ExitFailure
	}
	return ExitOK
}

func runList(cfg *config.Config, proc *processor.Processor, spin *spinner, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	names := fs.Bool("names", false, "solo nombres enviables, uno por línea")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: argumento inesperado %q\n", fs.Arg(0))
		return ExitUsage
	}
	spin.status("Buscando y revisando las facturas pendientes")
	candidates, err := proc.Candidates()
	spin.halt()
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return ExitFailure
	}
	if *names {
		for _, c := range candidates {
			if c.State.Sendable() {
				fmt.Fprintln(stdout, c.File)
			}
		}
		return ExitOK
	}
	newConsole(stdout).candidates(cfg.WatchDirectory, candidates)
	return ExitOK
}

func runPDF(ctx context.Context, proc *processor.Processor, spin *spinner, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("pdf", flag.ContinueOnError)
	fs.SetOutput(stderr)
	pending := fs.Bool("pending", false, "descargar los PDFs ausentes según el ledger")
	id := fs.String("id", "", "limitar a un documento (SETT100065)")
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "ERROR: argumento inesperado %q\n", fs.Arg(0))
		return ExitUsage
	}
	if !*pending && *id == "" {
		fmt.Fprintln(stderr, "ERROR: indique --pending o --id <ID>")
		return ExitUsage
	}

	con := newConsole(stdout)
	work := make([]processor.PendingPDF, 0, 4)
	spin.status("Buscando PDFs pendientes")
	ledgerPDFs := proc.PendingPDFs()
	spin.halt()
	for _, item := range ledgerPDFs {
		if *id != "" {
			if item.ID != *id {
				continue
			}
			work = append(work, item) // --id reporta también el que ya está
			continue
		}
		if !item.Present {
			work = append(work, item)
		}
	}
	if *id != "" && len(work) == 0 {
		fmt.Fprintf(stderr, "ERROR: el ID %q no figura como autorizado en el ledger\n", *id)
		return ExitFailure
	}
	if len(work) == 0 {
		fmt.Fprintln(stdout, "No hay PDFs pendientes.")
		return ExitOK
	}

	failures := 0
	for _, item := range work {
		if item.Present {
			con.pdfLine(true, item.ID, item.Target, "ya estaba")
			continue
		}
		spin.status("Descargando el PDF de " + item.ID)
		path, err := proc.FetchPDF(ctx, item)
		spin.halt()
		if err != nil {
			con.pdfLine(false, item.ID, item.Target, err.Error())
			failures++
			continue
		}
		con.pdfLine(true, item.ID, path, "")
	}
	if failures > 0 {
		return ExitFailure
	}
	return ExitOK
}

func runWatcher(ctx context.Context, cfg *config.Config, proc *processor.Processor, spin *spinner, stdout, stderr io.Writer, log *slog.Logger) int {
	w := watcher.New(proc, cfg.WatchDirectory, time.Second, log)
	con := newConsole(stdout)
	// Between files the live line says the watcher is alive and waiting;
	// Process replaces it with its own steps and halts it before the result.
	const idle = "Esperando facturas nuevas (Ctrl+C para detener)"
	w.Report = func(r processor.Result) {
		con.result(r)
		spin.status(idle)
	}
	log.Info("watcher iniciado",
		"directorio", cfg.WatchDirectory,
		"procesar_existentes", cfg.Execution.ProcessExistingOnStart,
		"pdf", cfg.PDFOutputDirectory)
	spin.status(idle)
	err := w.Run(ctx, cfg.Execution.ProcessExistingOnStart)
	spin.halt()
	if err != nil {
		fmt.Fprintf(stderr, "ERROR watcher: %v\n", err)
		return ExitFailure
	}
	log.Info("watcher detenido")
	return ExitOK
}

func runInteractive(ctx context.Context, cfg *config.Config, proc *processor.Processor, spin *spinner, in io.Reader, stdout, stderr io.Writer, log *slog.Logger) int {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 4*1024), 1<<20)
	paths, err := fsx.ListXML(cfg.WatchDirectory)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR: %v\n", err)
		return ExitFailure
	}
	for {
		if ctx.Err() != nil {
			fmt.Fprintln(stdout)
			return ExitOK
		}
		fmt.Fprintf(stdout, "\nPendientes en %s (%d):\n", cfg.WatchDirectory, len(paths))
		for i, p := range paths {
			fmt.Fprintf(stdout, "  %2d) %s\n", i+1, filepath.Base(p))
		}
		fmt.Fprint(stdout, "Enter=procesar todo · nº=archivo · nombre=archivo · r=refrescar · q=salir > ")
		if !sc.Scan() {
			fmt.Fprintln(stdout)
			return ExitOK
		}
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "q" || line == "quit" || line == "exit":
			return ExitOK
		case line == "r":
			// fallthrough to refresh
		case line == "":
			con := newConsole(stdout)
			spin.status("Buscando facturas pendientes")
			results := proc.ProcessEach(ctx, func(r processor.Result) { spin.halt(); con.result(r) })
			spin.halt()
			con.summary(results)
		default:
			if n, err := strconv.Atoi(line); err == nil {
				if n < 1 || n > len(paths) {
					fmt.Fprintf(stdout, "número fuera de rango (1..%d)\n", len(paths))
					break
				}
				newConsole(stdout).result(proc.Process(ctx, paths[n-1]))
				break
			}
			path, err := proc.ResolveFile(line)
			if err != nil {
				// Via slog: it reaches stderr and the SQLite logs table.
				log.Error("archivo no encontrado", "archivo", line, "detalle", err.Error())
				break
			}
			newConsole(stdout).result(proc.Process(ctx, path))
		}
		if paths, err = fsx.ListXML(cfg.WatchDirectory); err != nil {
			fmt.Fprintf(stderr, "ERROR: %v\n", err)
			return ExitFailure
		}
	}
}

func runInstall(cfgPath string, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		fmt.Fprintf(stderr, "ERROR: install no acepta argumentos (%q)\n", args[0])
		return ExitUsage
	}
	absCfg, err := filepath.Abs(cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR ruta de configuración %q: %v\n", cfgPath, err)
		return ExitUsage
	}
	createdCfg := false
	if _, err := os.Stat(absCfg); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(absCfg), 0o755); err != nil {
			fmt.Fprintf(stderr, "ERROR creando directorio para %s: %v\n", absCfg, err)
			return ExitUsage
		}
		if err := os.WriteFile(absCfg, []byte(config.DefaultJSON), 0o644); err != nil {
			fmt.Fprintf(stderr, "ERROR escribiendo %s: %v\n", absCfg, err)
			return ExitFailure
		}
		createdCfg = true
	} else if err != nil {
		fmt.Fprintf(stderr, "ERROR verificando %s: %v\n", absCfg, err)
		return ExitFailure
	}

	cfg, err := config.Load(absCfg)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR de configuración: %v\n", err)
		return ExitUsage
	}
	for _, dir := range cfg.Directories() {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(stderr, "ERROR creando el directorio %s: %v\n", dir, err)
			return ExitFailure
		}
	}
	ledPath := filepath.Join(cfg.LogsDirectory, "ledger.jsonl")
	led, err := ledger.Open(ledPath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR abriendo el ledger %s: %v\n", ledPath, err)
		return ExitFailure
	}
	entries := led.All()
	_ = led.Close()

	st, err := store.Open(cfg.DatabasePath)
	if err != nil {
		fmt.Fprintf(stderr, "ERROR inicializando SQLite %s: %v\n", cfg.DatabasePath, err)
		return ExitFailure
	}
	if err := st.BackfillLedger(entries, cfg.PDFOutputDirectory, processor.PDFName); err != nil {
		_ = st.Close()
		fmt.Fprintf(stderr, "ERROR importando ledger a SQLite: %v\n", err)
		return ExitFailure
	}
	_ = st.Close()

	if createdCfg {
		fmt.Fprintf(stdout, "[OK] config.json creado: %s\n", absCfg)
	} else {
		fmt.Fprintf(stdout, "[OK] config.json existente: %s\n", absCfg)
	}
	fmt.Fprintf(stdout, "[OK] directorios listos: in=%s processed=%s error=%s pdf=%s logs=%s attachments=%s\n",
		cfg.WatchDirectory, cfg.ProcessedDirectory, cfg.ErrorDirectory, cfg.PDFOutputDirectory, cfg.LogsDirectory, cfg.AttachmentsDirectory)
	fmt.Fprintf(stdout, "[OK] ledger listo: %s\n", ledPath)
	fmt.Fprintf(stdout, "[OK] base de datos SQLite lista: %s\n", cfg.DatabasePath)
	if createdCfg {
		fmt.Fprintln(stdout, "Recuerda configurar client_id, client_secret, saas_tenant_id, api_key y nit en config.json.")
	}
	return ExitOK
}

func exitFor(results ...processor.Result) int {
	authFailure, failed := false, false
	for _, r := range results {
		if r.AuthFailure {
			authFailure = true
		}
		if r.Status != processor.StatusProcessed {
			failed = true
		}
	}
	if authFailure {
		return ExitAuth
	}
	if failed {
		return ExitFailure
	}
	return ExitOK
}

// splitGlobal extracts --config/-c wherever it appears.
func splitGlobal(args []string) (string, []string, error) {
	var cfgPath string
	rest := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--config" || a == "-c":
			if i+1 >= len(args) {
				return "", nil, fmt.Errorf("%s requiere una ruta", a)
			}
			cfgPath = args[i+1]
			i++
		case strings.HasPrefix(a, "--config="):
			cfgPath = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-c="):
			cfgPath = strings.TrimPrefix(a, "-c=")
		default:
			rest = append(rest, a)
		}
	}
	return cfgPath, rest, nil
}
