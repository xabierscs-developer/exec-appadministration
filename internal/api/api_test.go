package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exec-appadministration/internal/auth"
	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/release"
	"exec-appadministration/internal/state"
)

type fakeRunner struct{ calls []string }

func (f *fakeRunner) Run(_ context.Context, c compose.Cmd) (compose.Output, error) {
	f.calls = append(f.calls, strings.Join(c.Args, " "))
	return compose.Output{}, nil
}
func (f *fakeRunner) Stream(_ context.Context, c compose.Cmd, on func(string)) error {
	on("app-1  | 2024-05-01T10:00:00Z hola")
	return nil
}

const appYAML = `id: demo
name: Demo
repo: x/demo
environments:
  pro:
    project: demo-pro
    files: [compose.yaml]
    capabilities: []
    images:
      - repo: ghcr.io/x/api
        variable: API_IMAGE
`

const tok = "0123456789abcdef-test"

func newTS(t *testing.T) (*httptest.Server, *fakeRunner, string) {
	t.Helper()
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "apps", "demo"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "apps", "demo", "app.yaml"), []byte(appYAML), 0o644)
	cat, err := catalog.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	dir := t.TempDir()
	cl := compose.NewClient(fr, "docker", filepath.Join(dir, "images"))
	st, _ := state.Open(filepath.Join(dir, "state.json"))
	au, _ := auth.New(tok)
	hostDir := filepath.Join(dir, "ops")
	_ = os.MkdirAll(hostDir, 0o755)
	mgr := ops.NewManager(2, time.Hour)
	t.Cleanup(mgr.Close)
	srv := NewServer(Server{Cat: cat, Compose: cl, Ops: mgr, Release: &release.Releaser{Compose: cl, State: st, PullTimeout: time.Second},
		Host: ops.SignalDir{Dir: hostDir}, Auth: au, Log: slog.New(slog.NewJSONHandler(io.Discard, nil)), HwmonDir: dir,
		OpTimeout: time.Second, PullTimeout: time.Second}, 1)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, fr, hostDir
}

func do(t *testing.T, method, url, body string, auth bool) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	if auth {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestAuthRequired(t *testing.T) {
	ts, _, _ := newTS(t)
	if c, _ := do(t, "GET", ts.URL+"/healthz", "", false); c != 200 {
		t.Fatal("healthz sin auth debe ser 200")
	}
	for _, p := range []string{"/v1/catalog", "/v1/deployments/demo:pro/status", "/v1/host/info", "/v1/operations/x"} {
		if c, _ := do(t, "GET", ts.URL+p, "", false); c != 401 {
			t.Errorf("%s: %d", p, c)
		}
	}
	if c, _ := do(t, "POST", ts.URL+"/v1/host/operations", `{"op":"reboot","requestId":"abcdefgh"}`, false); c != 401 {
		t.Error("POST sin auth")
	}
}

func TestCatalogAndHostInfo(t *testing.T) {
	ts, _, _ := newTS(t)
	c, b := do(t, "GET", ts.URL+"/v1/catalog", "", true)
	if c != 200 || !strings.Contains(b, `"project":"demo-pro"`) || strings.Contains(b, "AbsDir") {
		t.Fatal(c, b)
	}
	c, b = do(t, "GET", ts.URL+"/v1/host/info", "", true)
	if c != 200 || !strings.Contains(b, `"power":null`) {
		t.Fatal(c, b)
	}
}

func TestActionFlow(t *testing.T) {
	ts, fr, _ := newTS(t)
	url := ts.URL + "/v1/deployments/demo:pro/actions"
	if c, _ := do(t, "POST", url, `{"action":"rm -rf","requestId":"req-12345"}`, true); c != 400 {
		t.Fatal("acción inválida:", c)
	}
	if c, _ := do(t, "POST", url, `{"action":"pause","requestId":"req-12345"}`, true); c != 422 {
		t.Fatal("sin capability:", c)
	}
	if c, _ := do(t, "POST", ts.URL+"/v1/deployments/nope:pro/actions", `{"action":"stop","requestId":"req-12345"}`, true); c != 404 {
		t.Fatal(c)
	}
	if c, _ := do(t, "POST", url, `{"action":"stop","requestId":"req-12345","extra":1}`, true); c != 400 {
		t.Fatal("campos desconocidos:", c)
	}
	c, b := do(t, "POST", url, `{"action":"stop","requestId":"req-12345"}`, true)
	if c != 202 {
		t.Fatal(c, b)
	}
	var r struct{ OperationID string }
	_ = json.Unmarshal([]byte(b), &r)
	if c2, b2 := do(t, "POST", url, `{"action":"stop","requestId":"req-12345"}`, true); c2 != 202 || !strings.Contains(b2, r.OperationID) {
		t.Fatal("idempotencia:", c2, b2)
	}
	if c3, _ := do(t, "POST", url, `{"action":"restart","requestId":"req-12345"}`, true); c3 != 409 {
		t.Fatal("conflicto:", c3)
	}
	var op ops.Operation
	for i := 0; i < 200; i++ {
		_, ob := do(t, "GET", ts.URL+"/v1/operations/"+r.OperationID, "", true)
		_ = json.Unmarshal([]byte(ob), &op)
		if op.State == "succeeded" || op.State == "failed" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if op.State != "succeeded" || len(fr.calls) != 1 || !strings.Contains(fr.calls[0], "stop") {
		t.Fatalf("%+v %v", op, fr.calls)
	}
}

func TestReleaseValidation(t *testing.T) {
	ts, _, _ := newTS(t)
	url := ts.URL + "/v1/deployments/demo:pro/release"
	for _, img := range []string{"ghcr.io/x/api:latest", "ghcr.io/evil/api@sha256:" + strings.Repeat("a", 64)} {
		if c, _ := do(t, "POST", url, `{"image":"`+img+`","requestId":"req-12345"}`, true); c != 422 {
			t.Errorf("%s: %d", img, c)
		}
	}
	good := `{"image":"ghcr.io/x/api@sha256:` + strings.Repeat("a", 64) + `","requestId":"req-12345"}`
	if c, b := do(t, "POST", url, good, true); c != 202 {
		t.Fatal(c, b)
	}
}

func TestHostOps(t *testing.T) {
	ts, _, hostDir := newTS(t)
	if c, _ := do(t, "POST", ts.URL+"/v1/host/operations", `{"op":"bash","requestId":"req-12345"}`, true); c != 400 {
		t.Fatal(c)
	}
	if c, b := do(t, "POST", ts.URL+"/v1/host/operations", `{"op":"docker-prune","requestId":"req-12345"}`, true); c != 202 {
		t.Fatal(c, b)
	}
	for i := 0; i < 200; i++ {
		if _, err := os.Stat(filepath.Join(hostDir, "docker-prune")); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("no se escribió la señal")
}

func TestLogsSSEAndValidation(t *testing.T) {
	ts, _, _ := newTS(t)
	if c, _ := do(t, "GET", ts.URL+"/v1/deployments/demo:pro/logs?tail=abc", "", true); c != 400 {
		t.Fatal(c)
	}
	if c, _ := do(t, "GET", ts.URL+"/v1/deployments/demo:pro/logs?service=--rm", "", true); c != 400 {
		t.Fatal(c)
	}
	c, b := do(t, "GET", ts.URL+"/v1/deployments/demo:pro/logs?tail=5", "", true)
	if c != 200 || !strings.Contains(b, `data: {"ts":"2024-05-01T10:00:00Z","service":"app"`) {
		t.Fatal(c, b)
	}
}
