package main

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const appY = `id: demo
name: Demo
repo: x/demo
environments:
  pro:
    project: demo-pro
    files: [compose.yaml]
`

func hub(t *testing.T, y string) string {
	root := t.TempDir()
	d := filepath.Join(root, "apps", "demo")
	_ = os.MkdirAll(d, 0o755)
	if err := os.WriteFile(filepath.Join(d, "app.yaml"), []byte(y), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestStartupInvalidWithoutSnapshotFails(t *testing.T) {
	root := hub(t, "id: demo\nname: [roto")
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	_, err := loadStartupCatalog(log, root, filepath.Join(t.TempDir(), "snap.json"))
	if err == nil || !strings.Contains(err.Error(), "sin catalogo previo valido") || !strings.Contains(err.Error(), "app.yaml") {
		t.Fatalf("esperaba error claro, got %v", err)
	}
}

func TestStartupFallsBackToLastGood(t *testing.T) {
	root := hub(t, appY)
	snap := filepath.Join(t.TempDir(), "snap.json")
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	if c, err := loadStartupCatalog(log, root, snap); err != nil || len(c.Apps) != 1 {
		t.Fatal(err)
	}
	if _, err := os.Stat(snap); err != nil {
		t.Fatal("no se guardo la instantanea")
	}
	// el hub se corrompe: el reinicio sigue funcionando con el ultimo catalogo valido
	_ = os.WriteFile(filepath.Join(root, "apps", "demo", "app.yaml"), []byte("garbage: [\n"), 0o644)
	c, err := loadStartupCatalog(log, root, snap)
	if err != nil || len(c.Apps) != 1 || c.Apps["demo"] == nil {
		t.Fatalf("fallback: %v", err)
	}
	// pero una recarga explicita si informa del error
	if _, err := loadCatalog(log, root, snap); err == nil {
		t.Fatal("loadCatalog debe fallar con el hub invalido")
	}
}
