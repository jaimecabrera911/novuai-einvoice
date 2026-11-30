// Package watcher polls watch_directory and feeds new XML files to the engine.
//
// Polling (not fsnotify) is deliberate: the ERP typically drops files on an
// SMB/Azure Files share where inotify-style events do not arrive.
package watcher

import (
	"context"
	"log/slog"
	"os"
	"time"

	"novuai-einvoice/internal/fsx"
	"novuai-einvoice/internal/processor"
)

const (
	minCooldown = 15 * time.Second
	maxCooldown = 10 * time.Minute
)

type fileState struct {
	size int64
	mod  time.Time
}

// Watcher is the continuous-mode trigger.
type Watcher struct {
	proc     *processor.Processor
	dir      string
	interval time.Duration
	log      *slog.Logger
	// Report receives every result (the CLI prints it).
	Report func(processor.Result)

	seen     map[string]fileState
	attempts map[string]int
	cooldown map[string]time.Time
}

// New builds a Watcher.
func New(proc *processor.Processor, dir string, interval time.Duration, log *slog.Logger) *Watcher {
	if interval <= 0 {
		interval = time.Second
	}
	if log == nil {
		log = slog.Default()
	}
	return &Watcher{
		proc:     proc,
		dir:      dir,
		interval: interval,
		log:      log,
		Report:   func(processor.Result) {},
		seen:     map[string]fileState{},
		attempts: map[string]int{},
		cooldown: map[string]time.Time{},
	}
}

// Run blocks until ctx is cancelled. When processExisting is false, files
// already present at startup are recorded and skipped until they change.
func (w *Watcher) Run(ctx context.Context, processExisting bool) error {
	if !processExisting {
		w.prime()
	} else {
		w.scan(ctx)
	}
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			w.scan(ctx)
		}
	}
}

func (w *Watcher) prime() {
	paths, err := fsx.ListXML(w.dir)
	if err != nil {
		w.log.Error("watcher: no se pudo listar el directorio", "directorio", w.dir, "detalle", err.Error())
		return
	}
	for _, path := range paths {
		if st, ok := statOf(path); ok {
			w.seen[path] = st
		}
	}
	w.log.Info("watcher: archivos previos ignorados", "cantidad", len(paths))
}

func (w *Watcher) scan(ctx context.Context) {
	paths, err := fsx.ListXML(w.dir)
	if err != nil {
		w.log.Error("watcher: no se pudo listar el directorio", "directorio", w.dir, "detalle", err.Error())
		return
	}
	now := time.Now()
	for _, path := range paths {
		if ctx.Err() != nil {
			return
		}
		st, ok := statOf(path)
		if !ok {
			continue
		}
		if prev, known := w.seen[path]; known && prev == st {
			continue
		}
		if until, waiting := w.cooldown[path]; waiting && now.Before(until) {
			continue
		}
		res := w.proc.Process(ctx, path)
		w.Report(res)
		if res.Left {
			w.attempts[path]++
			w.cooldown[path] = now.Add(cooldown(w.attempts[path]))
			w.log.Warn("watcher: archivo en espera de reintento",
				"archivo", res.File, "intento", w.attempts[path], "detalle", res.Detail)
			continue
		}
		delete(w.attempts, path)
		delete(w.cooldown, path)
		delete(w.seen, path)
	}
}

func statOf(path string) (fileState, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return fileState{}, false
	}
	return fileState{size: fi.Size(), mod: fi.ModTime()}, true
}

func cooldown(attempt int) time.Duration {
	d := minCooldown
	for i := 1; i < attempt; i++ {
		d *= 2
		if d >= maxCooldown {
			return maxCooldown
		}
	}
	return d
}
