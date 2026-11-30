package fsx

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWaitStableAcceptsFinishedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.xml")
	if err := os.WriteFile(path, []byte("<Fe/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WaitStable(context.Background(), path, 5*time.Millisecond, time.Second); err != nil {
		t.Fatalf("WaitStable: %v", err)
	}
}

func TestWaitStableRejectsEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vacio.xml")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	err := WaitStable(context.Background(), path, 5*time.Millisecond, 80*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "vacío") {
		t.Fatalf("se esperaba error por archivo vacío, se obtuvo %v", err)
	}
}

func TestWaitStableRejectsMovingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creciendo.xml")
	if err := os.WriteFile(path, []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// Escribe cada 5 ms: con quiet=40 ms ninguna pareja de muestras puede
		// caer dentro del mismo intervalo (evita el test flaky por azar).
		for i := 0; i < 60; i++ {
			f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
			if err == nil {
				_, _ = f.WriteString("x")
				_ = f.Close()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	defer func() { <-done }()
	err := WaitStable(context.Background(), path, 40*time.Millisecond, 200*time.Millisecond)
	if err == nil {
		t.Fatal("se esperaba timeout: el archivo sigue creciendo")
	}
}

func TestUniquePath(t *testing.T) {
	dir := t.TempDir()
	if got := UniquePath(dir, "a.xml"); got != filepath.Join(dir, "a.xml") {
		t.Fatalf("libre = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.xml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := UniquePath(dir, "a.xml"); got != filepath.Join(dir, "a_2.xml") {
		t.Fatalf("colisión = %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_2.xml"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := UniquePath(dir, "a.xml"); got != filepath.Join(dir, "a_3.xml") {
		t.Fatalf("segunda colisión = %q", got)
	}
}

func TestMoveAvoidsOverwrite(t *testing.T) {
	base := t.TempDir()
	srcDir := filepath.Join(base, "src")
	dstDir := filepath.Join(base, "dst")
	for _, d := range []string{srcDir, dstDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	src := filepath.Join(srcDir, "factura.xml")
	if err := os.WriteFile(src, []byte("<Fe>nuevo</Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, "factura.xml"), []byte("<Fe>viejo</Fe>"), 0o644); err != nil {
		t.Fatal(err)
	}

	dst, err := Move(src, dstDir)
	if err != nil {
		t.Fatalf("Move: %v", err)
	}
	if dst != filepath.Join(dstDir, "factura_2.xml") {
		t.Fatalf("destino = %q", dst)
	}
	if Exists(src) {
		t.Fatal("el origen debe desaparecer")
	}
	old, _ := os.ReadFile(filepath.Join(dstDir, "factura.xml"))
	if string(old) != "<Fe>viejo</Fe>" {
		t.Fatal("el archivo existente fue sobrescrito")
	}
	fresh, _ := os.ReadFile(dst)
	if string(fresh) != "<Fe>nuevo</Fe>" {
		t.Fatalf("contenido movido = %q", fresh)
	}
}

func TestSafeName(t *testing.T) {
	cases := map[string]string{
		"SETT100065":         "SETT100065",
		`FE/0001:algo?*<>|"`: "FE_0001_algo______",
		"":                   "documento",
		"..":                 "documento",
	}
	for in, want := range cases {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, se esperaba %q", in, got, want)
		}
	}
}

func TestListXMLSortedByModTime(t *testing.T) {
	dir := t.TempDir()
	write := func(name string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("<Fe/>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("b.xml")
	write("a.xml")
	write("nota.txt")
	now := time.Now()
	if err := os.Chtimes(filepath.Join(dir, "b.xml"), now, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	paths, err := ListXML(dir)
	if err != nil {
		t.Fatalf("ListXML: %v", err)
	}
	if len(paths) != 2 {
		t.Fatalf("archivos = %v", paths)
	}
	if filepath.Base(paths[0]) != "b.xml" {
		t.Fatalf("orden = %v (se esperaba b.xml primero por mtime)", paths)
	}
}

func TestWriteUnique(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pdf")
	first, err := WriteUnique(dir, "SETT1_factura.pdf", []byte("uno"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := WriteUnique(dir, "SETT1_factura.pdf", []byte("dos"))
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("misma ruta %q", first)
	}
	data, _ := os.ReadFile(second)
	if string(data) != "dos" {
		t.Fatalf("contenido = %q", data)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".part") {
			t.Fatalf("quedó un archivo temporal: %s", e.Name())
		}
	}
}

func TestWaitStableEmptyFileFailsAtGraceNotTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fe-001.xml")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	err := WaitStable(context.Background(), path, 5*time.Millisecond, 30*time.Second)
	elapsed := time.Since(started)
	if err == nil {
		t.Fatal("se esperaba error: el archivo está vacío")
	}
	if !strings.Contains(err.Error(), "vacío") {
		t.Fatalf("el mensaje debe decir que está vacío: %v", err)
	}
	if strings.Contains(err.Error(), "30s") {
		t.Fatalf("no debe agotar el timeout completo: %v", err)
	}
	if elapsed > EmptyGrace+time.Second {
		t.Fatalf("tardó %s, se esperaba ~%s", elapsed, EmptyGrace)
	}
}

func TestWaitStableFileThatStartsEmptyThenGetsWritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "llega.xml")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = os.WriteFile(path, []byte("<Fe/>"), 0o644)
	}()
	if err := WaitStable(context.Background(), path, 5*time.Millisecond, 5*time.Second); err != nil {
		t.Fatalf("un archivo que empieza vacío y luego se escribe debe aceptarse: %v", err)
	}
}

func TestWaitStableReportsMtimeChurn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tocado.xml")
	if err := os.WriteFile(path, []byte("<Fe/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		base := time.Now()
		for i := 0; i < 80; i++ {
			_ = os.Chtimes(path, base.Add(time.Duration(i)*time.Second), base.Add(time.Duration(i)*time.Second))
			time.Sleep(5 * time.Millisecond)
		}
	}()
	err := WaitStable(context.Background(), path, 40*time.Millisecond, 200*time.Millisecond)
	<-done
	if err == nil {
		t.Fatal("se esperaba timeout por mtime cambiante")
	}
	if !strings.Contains(err.Error(), "sin cambiar el tamaño") {
		t.Fatalf("el mensaje debe distinguir el caso mtime: %v", err)
	}
}
