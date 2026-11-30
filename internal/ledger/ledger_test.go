package ledger

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppendAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := l.Append(Entry{SHA256: "aaa", State: StateAuthorized, ID: "SETT1", CUFE: "cufe", URLPDF: "http://pdf", StatusMessage: "Procesado Correctamente."}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := l.Append(Entry{SHA256: "bbb", State: StateAmbiguous}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	got, ok := l.Get("aaa")
	if !ok || got.State != StateAuthorized || got.ID != "SETT1" {
		t.Fatalf("entrada = %+v, ok=%v", got, ok)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if got, ok := reopened.Get("aaa"); !ok || got.URLPDF != "http://pdf" {
		t.Fatalf("tras reabrir: %+v, ok=%v", got, ok)
	} else if got.StatusMessage != "Procesado Correctamente." {
		t.Fatalf("status_message no sobrevivió al JSONL: %+v", got)
	}
	if got, ok := reopened.Get("bbb"); !ok || got.State != StateAmbiguous {
		t.Fatalf("esta    do ambiguo perdido: %+v, ok=%v", got, ok)
	}
}

func TestLastStateWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{SHA256: "aaa", State: StateRejected}); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(Entry{SHA256: "aaa", State: StateAuthorized, ID: "SETT9"}); err != nil {
		t.Fatal(err)
	}
	got, _ := l.Get("aaa")
	if got.State != StateAuthorized || got.ID != "SETT9" {
		t.Fatalf("estado final = %+v", got)
	}
	l.Close()
}

func TestCorruptLinesAreSkipped(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	content := "{\"sha256\":\"good\",\"state\":\"authorized\"}\n{truncado\n\n{\"sha256\":\"\",\"state\":\"authorized\"}\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := Open(path)
	if err != nil {
		t.Fatalf("Open no debe fallar por una línea corrupta: %v", err)
	}
	defer l.Close()
	if _, ok := l.Get("good"); !ok {
		t.Fatal("la línea válida no se cargó")
	}
	if _, ok := l.Get(""); ok {
		t.Fatal("una entrada sin sha256 no debe indexarse")
	}
}

func TestRejectsEntryWithoutHash(t *testing.T) {
	l, err := Open(filepath.Join(t.TempDir(), "ledger.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if err := l.Append(Entry{State: StateAuthorized}); err == nil {
		t.Fatal("se esperaba error")
	}
}
