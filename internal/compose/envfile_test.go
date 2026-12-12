package compose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"exec-appadministration/internal/catalog"
)

func TestEnvFileResolution(t *testing.T) {
	hub := t.TempDir()
	secrets := t.TempDir()
	d := dep()
	d.Env.AbsDir = hub
	d.App = &catalog.App{ID: "a", Dir: "a-dir"}
	c := NewClient(&fake{resp: func([]string) (Output, error) { return Output{}, nil }}, "docker", t.TempDir())
	c.SecretsDir = secrets

	_, err := c.EnvFile(d)
	if !errors.Is(err, ErrEnvFileMissing) || !strings.Contains(err.Error(), filepath.Join(hub, ".env.pro")) {
		t.Fatalf("esperaba ErrEnvFileMissing con ruta, got %v", err)
	}
	if err := c.Action(context.Background(), d, "stop"); !errors.Is(err, ErrEnvFileMissing) {
		t.Fatalf("la accion debe fallar sin ejecutar docker: %v", err)
	}

	_ = os.WriteFile(filepath.Join(hub, ".env.pro"), []byte("A=1"), 0o600)
	if p, err := c.EnvFile(d); err != nil || p != filepath.Join(hub, ".env.pro") {
		t.Fatalf("hub: %q %v", p, err)
	}
	// los secretos tienen prioridad (por id y por nombre de directorio)
	_ = os.MkdirAll(filepath.Join(secrets, "pro", "a-dir"), 0o755)
	_ = os.WriteFile(filepath.Join(secrets, "pro", "a-dir", ".env"), []byte("A=2"), 0o600)
	if p, _ := c.EnvFile(d); p != filepath.Join(secrets, "pro", "a-dir", ".env") {
		t.Fatalf("secretos (dir): %q", p)
	}
	_ = os.MkdirAll(filepath.Join(secrets, "pro", "a"), 0o755)
	_ = os.WriteFile(filepath.Join(secrets, "pro", "a", ".env"), []byte("A=3"), 0o600)
	if p, _ := c.EnvFile(d); p != filepath.Join(secrets, "pro", "a", ".env") {
		t.Fatalf("secretos (id): %q", p)
	}
	// sin envFile declarado no se exige nada
	d.Env.EnvFile = ""
	if p, err := c.EnvFile(d); p != "" || err != nil {
		t.Fatal(p, err)
	}
}

func TestSelfManagedActionBlocked(t *testing.T) {
	n := 0
	f := &fake{resp: func([]string) (Output, error) { n++; return Output{}, nil }}
	d := dep()
	d.Env.SelfManaged = true
	c := NewClient(f, "docker", t.TempDir())
	for _, a := range []string{"start", "stop", "restart", "shutdown", "pause", "unpause"} {
		if err := c.Action(context.Background(), d, a); !errors.Is(err, ErrSelfManaged) {
			t.Errorf("%s: %v", a, err)
		}
	}
	if n != 0 {
		t.Fatal("no debe invocarse docker")
	}
	if err := c.Up(context.Background(), d); err != nil { // release usa Up
		t.Fatal(err)
	}
}
