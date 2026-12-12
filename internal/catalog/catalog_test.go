package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const good = `id: libreria
name: Librería
repo: x/libreria
dependsOn: [db]
environments:
  pro:
    project: libreria-pro
    dir: .
    files: [compose.yaml]
    envFile: .env.pro
    autostart: true
    capabilities: [pause]
    images:
      - repo: ghcr.io/x/api
        variable: API_IMAGE
    health:
      services: [app]
`

const db = `id: db
name: DB
repo: x/db
environments:
  pro:
    project: db-pro
    files: [compose.yaml]
`

func write(t *testing.T, root, id, content string) {
	t.Helper()
	d := filepath.Join(root, "apps", id)
	_ = os.MkdirAll(d, 0o755)
	if err := os.WriteFile(filepath.Join(d, "app.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestLoadOK(t *testing.T) {
	root := t.TempDir()
	write(t, root, "libreria", good)
	write(t, root, "db", db)
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	d, ok := c.Deployment("libreria:pro")
	if !ok || d.Env.Health.TimeoutSeconds != 120 || !d.Env.HasCapability("pause") {
		t.Fatalf("deployment: %+v", d)
	}
	if _, ok := c.Deployment("libreria:xx"); ok {
		t.Fatal("no debería existir")
	}
	order := c.StartOrder(d)
	if len(order) != 2 || order[0].ID != "db:pro" {
		t.Fatalf("orden: %+v", order)
	}
}

func TestLoadInvalid(t *testing.T) {
	cases := map[string]string{
		"traversal": strings.Replace(good, "files: [compose.yaml]", "files: ['../../etc/x']", 1),
		"abs":       strings.Replace(good, "files: [compose.yaml]", "files: ['/etc/x']", 1),
		"project":   strings.Replace(good, "libreria-pro", "Bad Project;", 1),
		"cap":       strings.Replace(good, "[pause]", "[exec]", 1),
		"var":       strings.Replace(good, "API_IMAGE", "api-image", 1),
		"repo":      strings.Replace(good, "ghcr.io/x/api", "ghcr.io/X/../api", 1),
		"dep":       strings.Replace(good, "[db]", "[nope]", 1),
		"unknown":   strings.Replace(good, "autostart: true", "autostart: true\n    bogus: 1", 1),
		"selfpause": strings.Replace(good, "autostart: true", "autostart: true\n    selfManaged: true", 1),
		"envfile":   strings.Replace(good, ".env.pro", "../.env", 1),
	}
	for name, content := range cases {
		root := t.TempDir()
		write(t, root, "libreria", content)
		write(t, root, "db", db)
		if _, err := Load(root); err == nil {
			t.Errorf("%s: esperaba error", name)
		}
	}
}

func TestCycle(t *testing.T) {
	root := t.TempDir()
	write(t, root, "libreria", good)
	write(t, root, "db", db+"dependsOn: [libreria]\n")
	if _, err := Load(root); err == nil || !strings.Contains(err.Error(), "ciclo") {
		t.Fatalf("esperaba ciclo, got %v", err)
	}
}
