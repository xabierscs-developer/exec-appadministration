//go:build smoke

// Prueba de humo REAL: docker + docker compose reales contra testdata/hub.
// Ejecutar con scripts/smoke.sh (compila este test y lo corre en un contenedor con docker-cli y el socket).
package smoke

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"exec-appadministration/internal/api"
	"exec-appadministration/internal/auth"
	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/release"
	"exec-appadministration/internal/state"
)

const token = "smoke-token-0123456789"

type h struct {
	t   *testing.T
	url string
	st  *state.Store
	cl  *compose.Client
}

func (x *h) call(method, path, body string) (int, string) {
	x.t.Helper()
	req, _ := http.NewRequest(method, x.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		x.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

var reqN int

func (x *h) op(path, body string) map[string]any {
	x.t.Helper()
	reqN++
	body = strings.Replace(body, "RID", "smoke-req-"+time.Now().Format("150405")+"-"+string(rune('a'+reqN)), 1)
	c, b := x.call("POST", path, body)
	if c != 202 {
		x.t.Fatalf("POST %s: %d %s", path, c, b)
	}
	var r struct{ OperationID string }
	_ = json.Unmarshal([]byte(b), &r)
	deadline := time.Now().Add(4 * time.Minute)
	for time.Now().Before(deadline) {
		_, ob := x.call("GET", "/v1/operations/"+r.OperationID, "")
		var op map[string]any
		_ = json.Unmarshal([]byte(ob), &op)
		if s := op["state"]; s == "succeeded" || s == "failed" {
			x.t.Logf("%s %s -> %v %v rolledBackTo=%v", path, body, op["state"], op["message"], op["rolledBackTo"])
			return op
		}
		time.Sleep(300 * time.Millisecond)
	}
	x.t.Fatal("operacion no terminada")
	return nil
}

type status struct {
	State      string `json:"state"`
	Services   []struct{ Name, State, Health, Image string }
	Components map[string]state.Component
}

func (x *h) status(dep string) status {
	x.t.Helper()
	c, b := x.call("GET", "/v1/deployments/"+dep+"/status", "")
	if c != 200 {
		x.t.Fatalf("status %s: %d %s", dep, c, b)
	}
	var s status
	_ = json.Unmarshal([]byte(b), &s)
	return s
}

func (x *h) wantState(dep, want string) {
	x.t.Helper()
	// el estado agregado puede tardar un instante (health)
	var s status
	for i := 0; i < 30; i++ {
		if s = x.status(dep); s.State == want {
			return
		}
		time.Sleep(time.Second)
	}
	x.t.Fatalf("%s: esperaba %q, got %+v", dep, want, s)
}

func (x *h) action(dep, a string) {
	x.t.Helper()
	if op := x.op("/v1/deployments/"+dep+"/actions", `{"action":"`+a+`","requestId":"RID"}`); op["state"] != "succeeded" {
		x.t.Fatalf("%s %s: %v", dep, a, op)
	}
}

func digestRef(t *testing.T, tag string) string {
	t.Helper()
	if out, err := exec.Command("docker", "pull", tag).CombinedOutput(); err != nil {
		t.Fatalf("pull %s: %v %s", tag, err, out)
	}
	out, err := exec.Command("docker", "image", "inspect", "--format", "{{index .RepoDigests 0}}", tag).Output()
	if err != nil {
		t.Fatal(err)
	}
	_, dg, _ := strings.Cut(strings.TrimSpace(string(out)), "@")
	return "docker.io/library/nginx@" + dg
}

func copyDir(t *testing.T, src, dst string) {
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestSmoke(t *testing.T) {
	hubSrc := os.Getenv("SMOKE_HUB")
	if hubSrc == "" {
		hubSrc = "../../testdata/hub"
	}
	hub := t.TempDir()
	copyDir(t, hubSrc, hub)
	// proyectos propios (smoke-*) para no pisar despliegues reales/otros tests en el mismo daemon
	for _, a := range []string{"demo", "flaky"} {
		p := filepath.Join(hub, "apps", a, "app.yaml")
		b, _ := os.ReadFile(p)
		_ = os.WriteFile(p, []byte(strings.Replace(string(b), "project: "+a+"-pro", "project: smoke-"+a, 1)), 0o644)
	}
	stateDir := t.TempDir()
	cat, err := catalog.Load(hub)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"smoke-demo", "smoke-flaky"} {
		p := p
		t.Cleanup(func() { _ = exec.Command("docker", "compose", "-p", p, "down", "-v", "--remove-orphans").Run() })
	}
	runner := compose.ExecRunner{ExtraEnv: []string{"DOCKER_CONFIG=" + t.TempDir()}}
	cl := compose.NewClient(runner, "docker", filepath.Join(stateDir, "images"))
	st, _ := state.Open(filepath.Join(stateDir, "state.json"))
	au, _ := auth.New(token)
	mgr := ops.NewManager(4, time.Hour)
	t.Cleanup(mgr.Close)
	srv := api.NewServer(api.Server{Cat: cat, Compose: cl, Ops: mgr, State: st,
		Release: &release.Releaser{Compose: cl, State: st, PullTimeout: 3 * time.Minute},
		Host:    ops.SignalDir{Dir: t.TempDir()}, Auth: au, Log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
		HwmonDir: t.TempDir(), OpTimeout: 2 * time.Minute, PullTimeout: 3 * time.Minute}, 4)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	x := &h{t: t, url: ts.URL, st: st, cl: cl}

	good := digestRef(t, "nginx:alpine")
	bad := digestRef(t, "nginx:1.24-alpine")
	if good == bad {
		t.Fatal("las imagenes buena y mala deben diferir")
	}

	t.Run("start-stop-pause", func(t *testing.T) {
		x.t = t
		x.wantState("demo:pro", "missing")
		x.action("demo:pro", "start")
		x.wantState("demo:pro", "running")
		x.action("demo:pro", "pause")
		x.wantState("demo:pro", "paused")
		x.action("demo:pro", "unpause")
		x.wantState("demo:pro", "running")
		x.action("demo:pro", "stop")
		x.wantState("demo:pro", "stopped")
		x.action("demo:pro", "start")
		x.wantState("demo:pro", "running")
		x.action("demo:pro", "restart")
		x.wantState("demo:pro", "running")
		if c, b := x.call("GET", "/v1/deployments/demo:pro/stats", ""); c != 200 || !strings.Contains(b, `"service":"web"`) {
			t.Fatalf("stats: %d %s", c, b)
		}
		// pause no soportado en flaky (sin capability)
		if c, _ := x.call("POST", "/v1/deployments/flaky:pro/actions", `{"action":"pause","requestId":"smoke-nopause"}`); c != 422 {
			t.Fatalf("pause sin capability: %d", c)
		}
	})

	t.Run("logs-sse", func(t *testing.T) {
		x.t = t
		// historico (sin follow): termina solo
		c, b := x.call("GET", "/v1/deployments/demo:pro/logs?tail=20&service=web", "")
		if c != 200 || !strings.Contains(b, `data: {"ts":"`) || !strings.Contains(b, `"service":"web"`) {
			t.Fatalf("logs: %d %q", c, b)
		}
		// follow: llegan lineas nuevas generadas tras conectar y el stream se cierra al cancelar el cliente
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", x.url+"/v1/deployments/demo:pro/logs?tail=0&follow=true&service=web", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
			t.Fatalf("content-type %q", ct)
		}
		go func() { // genera una peticion HTTP a nginx -> linea de access log
			time.Sleep(time.Second)
			_ = exec.Command("docker", "compose", "-p", "smoke-demo", "exec", "-T", "web", "wget", "-q", "-O", "/dev/null", "http://127.0.0.1/smoke-marker").Run()
		}()
		sc := bufio.NewScanner(resp.Body)
		found := false
		for sc.Scan() {
			if strings.Contains(sc.Text(), "smoke-marker") {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("no llego la linea nueva por SSE")
		}
		cancel()
	})

	t.Run("release-ok-y-rollback-por-healthcheck-real", func(t *testing.T) {
		x.t = t
		x.action("flaky:pro", "start") // imagen por defecto del compose (nginx:alpine)
		x.wantState("flaky:pro", "running")

		op := x.op("/v1/deployments/flaky:pro/release", `{"image":"`+good+`","requestId":"RID"}`)
		if op["state"] != "succeeded" {
			t.Fatalf("release bueno: %v", op)
		}
		s := x.status("flaky:pro")
		if s.State != "running" || s.Components["docker.io/library/nginx"].Image != good || s.Services[0].Image != good {
			t.Fatalf("tras release bueno: %+v", s)
		}

		op = x.op("/v1/deployments/flaky:pro/release", `{"image":"`+bad+`","requestId":"RID"}`)
		if op["state"] != "failed" || op["rolledBackTo"] != good {
			t.Fatalf("esperaba failed + rolledBackTo=%s: %v", good, op)
		}
		x.wantState("flaky:pro", "running")
		s = x.status("flaky:pro")
		if s.Components["docker.io/library/nginx"].Image != good || s.Services[0].Image != good {
			t.Fatalf("estado incoherente tras rollback: %+v", s)
		}
		ov, _ := os.ReadFile(cl.OverridePath("smoke-flaky"))
		if !strings.Contains(string(ov), good) || strings.Contains(string(ov), bad) {
			t.Fatalf("override incoherente: %s", ov)
		}
		// state.json en disco coincide
		raw, _ := os.ReadFile(filepath.Join(stateDir, "state.json"))
		if !strings.Contains(string(raw), good) || strings.Contains(string(raw), strings.TrimPrefix(bad, "docker.io/library/nginx@")) {
			t.Fatalf("state.json: %s", raw)
		}
		// de nuevo con idempotencia: repetir la misma peticion no relanza nada
		// (se cubre en tests unitarios); aqui comprobamos rollback explicito al bueno
		op = x.op("/v1/deployments/flaky:pro/rollback", `{"image":"`+good+`","requestId":"RID"}`)
		if op["state"] != "succeeded" {
			t.Fatalf("rollback explicito: %v", op)
		}
		x.action("flaky:pro", "shutdown")
		x.wantState("flaky:pro", "missing")
	})
}
