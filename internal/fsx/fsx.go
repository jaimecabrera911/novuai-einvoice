// Package fsx holds the file-system primitives shared by the processor and the
// watcher: stability detection, collision-safe moves and name sanitising.
package fsx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Exists reports whether path exists (any type).
func Exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// EmptyGrace is how long a 0-byte file is tolerated before declaring it empty.
// A file that never grows is a failed copy, not an in-progress write, and
// reporting that at once beats burning the full stability timeout.
const EmptyGrace = time.Second

// WaitStable blocks until the file's size and mtime are unchanged across two
// consecutive observations `quiet` apart.
//
// A static 0-byte file fails after EmptyGrace; a file that keeps changing fails
// at `timeout` with which dimension moved (size vs mtime only).
func WaitStable(ctx context.Context, path string, quiet, timeout time.Duration) error {
	if quiet <= 0 {
		quiet = 200 * time.Millisecond
	}
	deadline := time.Now().Add(timeout)
	var lastSize int64 = -1
	var lastMod time.Time
	var emptySince time.Time
	stable, sizeChanges := 0, 0
	for {
		fi, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if fi.Size() == 0 {
			if emptySince.IsZero() {
				emptySince = time.Now()
			}
			if time.Since(emptySince) >= EmptyGrace {
				return fmt.Errorf("archivo vacío (0 bytes sin cambios en %s): copia o escritura incompleta", EmptyGrace)
			}
		} else {
			emptySince = time.Time{}
			if fi.Size() == lastSize && fi.ModTime().Equal(lastMod) {
				stable++
				if stable >= 2 {
					return nil
				}
			} else {
				if lastSize >= 0 && fi.Size() != lastSize {
					sizeChanges++
				}
				stable = 0
			}
			lastSize, lastMod = fi.Size(), fi.ModTime()
		}
		if time.Now().After(deadline) {
			if lastSize <= 0 {
				return fmt.Errorf("archivo vacío (0 bytes) tras %s", timeout)
			}
			if sizeChanges == 0 {
				return fmt.Errorf("la fecha de modificación cambia sin cambiar el tamaño tras %s (último %d B): ¿antivirus o sincronización tocando el archivo?", timeout, lastSize)
			}
			return fmt.Errorf("sigue cambiando tras %s (%d cambios de tamaño, último %d B): ¿el ERP aún escribe?", timeout, sizeChanges, lastSize)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(quiet):
		}
	}
}

// UniquePath returns the first free path in dir for name, appending _2, _3…
// before the extension. Never overwrites evidence.
func UniquePath(dir, name string) string {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := filepath.Join(dir, name)
	for i := 2; Exists(candidate); i++ {
		candidate = filepath.Join(dir, fmt.Sprintf("%s_%d%s", stem, i, ext))
	}
	return candidate
}

// SafeName strips path separators and Windows-reserved characters.
func SafeName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "documento"
	}
	s = strings.NewReplacer(
		"/", "_", `\`, "_", ":", "_", "*", "_", "?", "_",
		`"`, "_", "<", "_", ">", "_", "|", "_",
	).Replace(s)
	s = strings.Trim(s, ". ")
	if s == "" {
		return "documento"
	}
	return s
}

// WriteUnique writes data to a collision-free name inside dir.
// The write goes through a .part file and a rename so a crash never leaves a
// truncated artifact under the final name (which callers may reuse).
func WriteUnique(dir, name string, data []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	dst := UniquePath(dir, SafeName(name))
	tmp := dst + ".part"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", err
	}
	return dst, nil
}

// Move renames src into dstDir (creating it), falling back to copy+fsync+delete
// when rename fails: EXDEV across volumes, destination exists, SMB quirks.
func Move(src, dstDir string) (string, error) {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return "", err
	}
	dst := UniquePath(dstDir, filepath.Base(src))
	if err := os.Rename(src, dst); err == nil {
		return dst, nil
	}
	if _, err := os.Stat(src); err != nil {
		return "", err
	}
	tmp := dst + ".part"
	if err := copyFile(src, tmp); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("movimiento por copia a %s: %w", dst, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("movimiento por copia a %s: %w", dst, err)
	}
	if err := os.Remove(src); err != nil {
		return dst, fmt.Errorf("copiado en %s pero el original sigue en %s: %w", dst, src, err)
	}
	return dst, nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// ListXML returns the .xml files of dir sorted by mtime, then name.
func ListXML(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", dir, err)
	}
	type item struct {
		path string
		mod  time.Time
	}
	items := make([]item, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".xml") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		items = append(items, item{path: filepath.Join(dir, e.Name()), mod: info.ModTime()})
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].mod.Equal(items[j].mod) {
			return items[i].path < items[j].path
		}
		return items[i].mod.Before(items[j].mod)
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.path
	}
	return out, nil
}
