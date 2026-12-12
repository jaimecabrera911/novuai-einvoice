package processor

import (
	"archive/zip"
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ParseAttachmentList splits a comma-separated -a/--adjuntos value into clean filenames.
func ParseAttachmentList(raw string) ([]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		name := strings.TrimSpace(p)
		if name == "" {
			return nil, fmt.Errorf("lista de adjuntos contiene un nombre vacío (%q)", raw)
		}
		out = append(out, name)
	}
	return out, nil
}

type attachmentPayload struct {
	filename    string
	data        []byte
	isZip       bool
	sourcePaths []string
}

// PrepareAttachments validates every file in names inside dir. When only one
// file is given, it returns the raw file without compression; when multiple
// files are given, it compresses them into a ZIP archive.
func PrepareAttachments(dir string, names []string) (attachmentPayload, error) {
	if len(names) == 0 {
		return attachmentPayload{}, fmt.Errorf("no se indicaron archivos adjuntos")
	}
	if len(names) == 1 {
		absFile, err := resolveAttachmentFile(dir, names[0])
		if err != nil {
			return attachmentPayload{}, err
		}
		data, err := os.ReadFile(absFile)
		if err != nil {
			return attachmentPayload{}, fmt.Errorf("leyendo adjunto %q: %w", names[0], err)
		}
		return attachmentPayload{
			filename:    filepath.Base(absFile),
			data:        data,
			isZip:       false,
			sourcePaths: []string{absFile},
		}, nil
	}
	zipData, sourcePaths, err := buildAttachmentsZip(dir, names)
	if err != nil {
		return attachmentPayload{}, err
	}
	return attachmentPayload{
		data:        zipData,
		isZip:       true,
		sourcePaths: sourcePaths,
	}, nil
}

func resolveAttachmentFile(dir, rawName string) (string, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("directorio de adjuntos inválido %q: %w", dir, err)
	}
	name := strings.TrimSpace(rawName)
	if name == "" {
		return "", fmt.Errorf("nombre de archivo adjunto vacío")
	}
	if filepath.IsAbs(name) {
		return "", fmt.Errorf("el adjunto %q debe ser relativo a %s", name, dir)
	}
	absFile := filepath.Clean(filepath.Join(absDir, name))
	rel, err := filepath.Rel(absDir, absFile)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("el adjunto %q sale del directorio permitido %s", name, dir)
	}
	info, err := os.Stat(absFile)
	if err != nil {
		return "", fmt.Errorf("adjunto %q no encontrado en %s: %w", name, dir, err)
	}
	if info.IsDir() {
		return "", fmt.Errorf("adjunto %q es un directorio, se esperaba un archivo", name)
	}
	return absFile, nil
}

// BuildAttachmentsZip validates that every file in names exists inside dir
// and compresses all of them into a single in-memory ZIP archive.
func BuildAttachmentsZip(dir string, names []string) ([]byte, error) {
	data, _, err := buildAttachmentsZip(dir, names)
	return data, err
}

func buildAttachmentsZip(dir string, names []string) ([]byte, []string, error) {
	if len(names) == 0 {
		return nil, nil, fmt.Errorf("no se indicaron archivos adjuntos")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("directorio de adjuntos inválido %q: %w", dir, err)
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	seen := make(map[string]struct{}, len(names))
	sourcePaths := make([]string, 0, len(names))

	for _, rawName := range names {
		absFile, err := resolveAttachmentFile(dir, rawName)
		if err != nil {
			_ = zw.Close()
			return nil, nil, err
		}
		rel, _ := filepath.Rel(absDir, absFile)
		zipEntryName := filepath.ToSlash(rel)
		if _, dup := seen[zipEntryName]; dup {
			_ = zw.Close()
			return nil, nil, fmt.Errorf("adjunto duplicado en la lista: %q", rawName)
		}
		seen[zipEntryName] = struct{}{}
		sourcePaths = append(sourcePaths, absFile)

		data, err := os.ReadFile(absFile)
		if err != nil {
			_ = zw.Close()
			return nil, nil, fmt.Errorf("leyendo adjunto %q: %w", rawName, err)
		}
		fw, err := zw.Create(zipEntryName)
		if err != nil {
			_ = zw.Close()
			return nil, nil, fmt.Errorf("agregando %q al zip: %w", rawName, err)
		}
		if _, err := fw.Write(data); err != nil {
			_ = zw.Close()
			return nil, nil, fmt.Errorf("escribiendo %q en zip: %w", rawName, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, nil, fmt.Errorf("cerrando archivo zip: %w", err)
	}
	return buf.Bytes(), sourcePaths, nil
}
