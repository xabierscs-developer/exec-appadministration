package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"exec-appadministration/internal/auth"
	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/release"
	"exec-appadministration/internal/state"
)

// scriptRunner simula docker: falla `up` si el ultimo --env-file contiene failMarker.
type scriptRunner struct {
	mu         sync.Mutex
	calls      []string
	failMarker string
}

func (f *scriptRunner) Run(_ context.Context, c compose.Cmd) (compose.Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, strings.Join(c.Args, " "))
	var envFile string
	isUp := false
	for i, a := range c.Args {
		if a == "--env-file" && i+1 < len(c.Args) {
			envFile = c.Args[i+1]
		}
		isUp = isUp || a == "up"
	}
	if isUp && f.failMarker != "" {
		if b, _ := os.ReadFile(envFile); strings.Contains(string(b), f.failMarker) {
			return compose.Output{Stderr: []byte("container unhealthy")}, errors.New("exit 1")
		}
	}
	return compose.Output{}, nil
}
func (f *scriptRunner) Stream(context.Context, compose.Cmd, func(string)) error { return nil }

const selfYAML = `id: platform
name: Platform
repo: x/platform
dependsOn: []
environments:
  pro:
    project: platform
    dir: .
    files: [compose.yaml]
    envFile: .env.pro
    autostart: true
    selfManaged: true
    capabilities: []
    images:
      - repo: ghcr.io/x/api
        variable: API_IMAGE
    health: {services: [api], timeoutSeconds: 30}
`

const otherYAML = `id: other
name: Other
repo: x/other
dependsOn: [platform]
environments:
  pro:
    project: other-pro
    dir: .
    files: [compose.yaml]
    envFile: .env.pro
    autostart: false
    capabilities: [pause]
    images:
      - repo: ghcr.io/x/api
        variable: API_IMAGE
    health: {services: [app], timeoutSeconds: 30}
`

type env struct {
	ts   *httptest.Server
	fr   *scriptRunner
	root string
	st   *state.Store
	cl   *compose.Client
}

func writeApp(t *testing.T, root, id, y string, withEnv bool) {
	t.Helper()
	d := filepath.Join(root, "apps", id)
	_ = os.MkdirAll(d, 0o755)
	_ = os.WriteFile(filepath.Join(d, "app.yaml"), []byte(y), 0o644)
	if withEnv {
		_ = os.WriteFile(filepath.Join(d, ".env.pro"), []byte("A=1\n"), 0o600)
	}
}

func newEnv(t *testing.T, withEnvFile bool) *env {
	t.Helper()
	root := t.TempDir()
	writeApp(t, root, "platform", selfYAML, withEnvFile)
	writeApp(t, root, "other", otherYAML, withEnvFile)
	cat, err := catalog.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	fr := &scriptRunner{}
	dir := t.TempDir()
	cl := compose.NewClient(fr, "docker", filepath.Join(dir, "images"))
	st, _ := state.Open(filepath.Join(dir, "state.json"))
	au, _ := auth.New(tok)
	mgr := ops.NewManager(2, time.Hour)
	t.Cleanup(mgr.Close)
	srv := NewServer(Server{Cat: cat, Compose: cl, Ops: mgr, State: st,
		Release: &release.Releaser{Compose: cl, State: st, PullTimeout: time.Second},
		Reload:  func() (*catalog.Catalog, error) { return catalog.Load(root) },
		Host:    ops.SignalDir{Dir: dir}, Auth: au, Log: slog.New(slog.NewJSONHandler(io.Discard, nil)), HwmonDir: dir,
		OpTimeout: 2 * time.Second, PullTimeout: time.Second}, 2)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &env{ts, fr, root, st, cl}
}

func (e *env) wait(t *testing.T, opID string) ops.Operation {
	t.Helper()
	var op ops.Operation
	for i := 0; i < 400; i++ {
		_, b := do(t, "GET", e.ts.URL+"/v1/operations/"+opID, "", true)
		_ = json.Unmarshal([]byte(b), &op)
		if op.State == "succeeded" || op.State == "failed" {
			return op
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("operacion no terminada", op)
	return op
}

func (e *env) post(t *testing.T, path, body string) (int, string, string) {
	t.Helper()
	c, b := do(t, "POST", e.ts.URL+path, body, true)
	var r struct{ OperationID string }
	_ = json.Unmarshal([]byte(b), &r)
	return c, b, r.OperationID
}

func TestSelfManagedRejectsMutatingActions(t *testing.T) {
	e := newEnv(t, true)
	for i, a := range []string{"start", "stop", "restart", "shutdown", "pause", "unpause"} {
		body := `{"action":"` + a + `","requestId":"req-self-` + string(rune('a'+i)) + `"}`
		c, b, _ := e.post(t, "/v1/deployments/platform:pro/actions", body)
		if c != 409 || !strings.Contains(b, `"code":"SELF_MANAGED"`) {
			t.Errorf("%s: %d %s", a, c, b)
		}
	}
	if len(e.fr.calls) != 0 {
		t.Fatalf("no debe ejecutarse docker: %v", e.fr.calls)
	}
	if c, b := do(t, "GET", e.ts.URL+"/v1/deployments/platform:pro/status", "", true); c != 200 || !strings.Contains(b, `"selfManaged":true`) {
		t.Fatal(c, b)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/platform:pro/stats", "", true); c != 200 {
		t.Fatal("stats", c)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/platform:pro/logs?tail=1", "", true); c != 200 {
		t.Fatal("logs", c)
	}
	img := `{"image":"ghcr.io/x/api@sha256:` + strings.Repeat("a", 64) + `","requestId":"req-rel-1"}`
	c, b, id := e.post(t, "/v1/deployments/platform:pro/release", img)
	if c != 202 || e.wait(t, id).State != "succeeded" {
		t.Fatal(c, b)
	}
	if _, b := do(t, "GET", e.ts.URL+"/v1/catalog", "", true); !strings.Contains(b, `"selfManaged":true`) {
		t.Fatal(b)
	}
}

func TestStartSkipsSelfManagedDependency(t *testing.T) {
	e := newEnv(t, true)
	c, b, id := e.post(t, "/v1/deployments/other:pro/actions", `{"action":"start","requestId":"req-start-1"}`)
	if c != 202 || e.wait(t, id).State != "succeeded" {
		t.Fatal(c, b)
	}
	for _, call := range e.fr.calls {
		if strings.Contains(call, "-p platform ") {
			t.Fatalf("start no debe tocar el despliegue selfManaged: %v", e.fr.calls)
		}
	}
}

func TestReleaseRolledBackToInOperationAndState(t *testing.T) {
	e := newEnv(t, true)
	imgA := "ghcr.io/x/api@sha256:" + strings.Repeat("a", 64)
	imgB := "ghcr.io/x/api@sha256:" + strings.Repeat("b", 64)
	c, b, id := e.post(t, "/v1/deployments/other:pro/release", `{"image":"`+imgA+`","requestId":"req-rel-a"}`)
	if c != 202 || e.wait(t, id).State != "succeeded" {
		t.Fatal(c, b)
	}
	e.fr.failMarker = strings.Repeat("b", 64)
	c, b, id = e.post(t, "/v1/deployments/other:pro/release", `{"image":"`+imgB+`","requestId":"req-rel-b"}`)
	if c != 202 {
		t.Fatal(c, b)
	}
	e.wait(t, id)
	_, raw := do(t, "GET", e.ts.URL+"/v1/operations/"+id, "", true)
	var op map[string]any
	_ = json.Unmarshal([]byte(raw), &op)
	if op["state"] != "failed" || op["rolledBackTo"] != imgA {
		t.Fatalf("esperaba failed + rolledBackTo=%s: %s", imgA, raw)
	}
	comp := e.st.Get("other:pro")["ghcr.io/x/api"]
	if comp.Image != imgA {
		t.Fatalf("estado incoherente: %+v", comp)
	}
	if o, _ := os.ReadFile(e.cl.OverridePath("other-pro")); !strings.Contains(string(o), imgA) || strings.Contains(string(o), imgB) {
		t.Fatalf("override: %s", o)
	}
	e.fr.failMarker = ""
	imgC := "ghcr.io/x/api@sha256:" + strings.Repeat("c", 64)
	c, b, id = e.post(t, "/v1/deployments/other:pro/release", `{"image":"`+imgC+`","requestId":"req-rel-c"}`)
	if c != 202 || e.wait(t, id).State != "succeeded" {
		t.Fatal(c, b)
	}
	_, sb := do(t, "GET", e.ts.URL+"/v1/deployments/other:pro/status", "", true)
	var st struct {
		Components map[string]state.Component `json:"components"`
	}
	_ = json.Unmarshal([]byte(sb), &st)
	got := st.Components["ghcr.io/x/api"]
	if got.Image != imgC || got.Previous != imgA {
		t.Fatalf("components: %s", sb)
	}
}

func TestMissingEnvFileClearError(t *testing.T) {
	e := newEnv(t, false)
	c, b := do(t, "GET", e.ts.URL+"/v1/deployments/other:pro/status", "", true)
	if c != 409 || !strings.Contains(b, `"code":"ENV_FILE_MISSING"`) || !strings.Contains(b, ".env.pro") {
		t.Fatal(c, b)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/other:pro/logs", "", true); c != 409 {
		t.Fatal("logs", c)
	}
	c, _, id := e.post(t, "/v1/deployments/other:pro/actions", `{"action":"restart","requestId":"req-env-1"}`)
	if c != 202 {
		t.Fatal(c)
	}
	if op := e.wait(t, id); op.State != "failed" || !strings.Contains(op.Message, "falta el fichero de entorno") {
		t.Fatalf("%+v", op)
	}
}

func TestCatalogReload(t *testing.T) {
	e := newEnv(t, true)
	if c, _ := do(t, "POST", e.ts.URL+"/v1/catalog/reload", "", false); c != 401 {
		t.Fatal("reload sin auth:", c)
	}
	third := strings.NewReplacer("id: other", "id: third", "project: other-pro", "project: third-pro", "dependsOn: [platform]", "dependsOn: []").Replace(otherYAML)
	writeApp(t, e.root, "third", third, true)
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/third:pro/status", "", true); c != 404 {
		t.Fatal("aun no deberia existir:", c)
	}
	if c, b := do(t, "POST", e.ts.URL+"/v1/catalog/reload", "", true); c != 200 || !strings.Contains(b, `"apps":3`) {
		t.Fatal(c, b)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/third:pro/status", "", true); c != 200 {
		t.Fatal("tras reload:", c)
	}
	writeApp(t, e.root, "third", "id: third\nname: [roto", false)
	c, b := do(t, "POST", e.ts.URL+"/v1/catalog/reload", "", true)
	if c != 422 || !strings.Contains(b, "CATALOG_INVALID") || !strings.Contains(b, "third") {
		t.Fatal(c, b)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/other:pro/status", "", true); c != 200 {
		t.Fatal("el catalogo anterior debe seguir activo:", c)
	}
	if c, _ := do(t, "GET", e.ts.URL+"/v1/deployments/third:pro/status", "", true); c != 200 {
		t.Fatal("el catalogo anterior (con third valido) debe seguir activo:", c)
	}
}
