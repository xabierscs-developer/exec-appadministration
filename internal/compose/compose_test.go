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

type fake struct {
	calls []string
	resp  func(args []string) (Output, error)
}

func (f *fake) Run(_ context.Context, c Cmd) (Output, error) {
	f.calls = append(f.calls, strings.Join(c.Args, " "))
	return f.resp(c.Args)
}
func (f *fake) Stream(_ context.Context, c Cmd, on func(string)) error {
	f.calls = append(f.calls, strings.Join(c.Args, " "))
	on("app-1  | 2024-05-01T10:00:00.5Z hola | mundo")
	return nil
}

var appDir string

func TestMain(m *testing.M) {
	d, _ := os.MkdirTemp("", "hub")
	appDir = filepath.ToSlash(d)
	_ = os.WriteFile(filepath.Join(d, ".env.pro"), []byte("A=1\n"), 0o600)
	code := m.Run()
	_ = os.RemoveAll(d)
	os.Exit(code)
}

func dep() catalog.Deployment {
	return catalog.Deployment{ID: "a:pro", EnvName: "pro", Env: &catalog.Env{
		Project: "a-pro", AbsDir: appDir, Files: []string{"compose.yaml", "compose.pre.yaml"}, EnvFile: ".env.pro",
		Capabilities: []string{"pause"}, Health: catalog.Health{Services: []string{"app"}, TimeoutSeconds: 30},
	}}
}

func TestStatusRunning(t *testing.T) {
	f := &fake{resp: func(a []string) (Output, error) {
		switch {
		case a[0] == "compose":
			return Output{Stdout: []byte(`{"ID":"abcdef123456789","Service":"app"}` + "\n" + `{"ID":"def","Service":"job"}`)}, nil
		case a[0] == "inspect":
			return Output{Stdout: []byte(`[
{"Id":"abcdef123456789abc","Image":"sha256:i1","Config":{"Image":"ghcr.io/x/api@sha256:aa"},"RestartCount":2,"State":{"Status":"running","StartedAt":"t","Health":{"Status":"healthy"}}},
{"Id":"def","Image":"sha256:i2","Config":{"Image":"busybox"},"State":{"Status":"exited"}}]`)}, nil
		default:
			return Output{Stdout: []byte(`[{"Id":"sha256:i1","RepoDigests":["ghcr.io/x/api@sha256:aa"]}]`)}, nil
		}
	}}
	st, err := NewClient(f, "docker", t.TempDir()).Status(context.Background(), dep())
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "running" || len(st.Services) != 2 || st.Services[0].Restarts != 2 || st.Services[0].Name != "app" || st.Services[0].ImageDigest != "sha256:aa" {
		t.Fatalf("%+v", st)
	}
	if !strings.Contains(f.calls[0], "-p a-pro") || !strings.Contains(f.calls[0], "-f "+appDir+"/compose.pre.yaml") {
		t.Fatalf("args: %s", f.calls[0])
	}
}

func TestStatusMissing(t *testing.T) {
	f := &fake{resp: func([]string) (Output, error) { return Output{}, nil }}
	st, err := NewClient(f, "docker", t.TempDir()).Status(context.Background(), dep())
	if err != nil || st.State != "missing" {
		t.Fatal(st, err)
	}
}

func TestAggregate(t *testing.T) {
	r := func(s, h string) ServiceStatus { return ServiceStatus{Name: "app", State: s, Health: h} }
	cases := []struct {
		in   []ServiceStatus
		want string
	}{
		{[]ServiceStatus{r("running", "healthy")}, "running"},
		{[]ServiceStatus{r("running", "unhealthy")}, "degraded"},
		{[]ServiceStatus{r("paused", "none")}, "paused"},
		{[]ServiceStatus{r("exited", "none")}, "stopped"},
		{[]ServiceStatus{r("restarting", "none")}, "degraded"},
	}
	for _, c := range cases {
		if got := aggregate(c.in, []string{"app"}); got != c.want {
			t.Errorf("%+v: %s != %s", c.in, got, c.want)
		}
	}
	if aggregate([]ServiceStatus{r("running", "healthy")}, []string{"app", "spa"}) != "degraded" {
		t.Error("servicio esperado ausente debería degradar")
	}
}

func TestActions(t *testing.T) {
	f := &fake{resp: func([]string) (Output, error) { return Output{}, nil }}
	c := NewClient(f, "docker", t.TempDir())
	d := dep()
	for _, a := range []string{"start", "stop", "restart", "shutdown", "pause", "unpause"} {
		if err := c.Action(context.Background(), d, a); err != nil {
			t.Fatalf("%s: %v", a, err)
		}
	}
	if err := c.Action(context.Background(), d, "exec"); err == nil {
		t.Fatal("acción arbitraria aceptada")
	}
	d.Env.Capabilities = nil
	if err := c.Action(context.Background(), d, "pause"); !errors.Is(err, ErrNoCapability) {
		t.Fatalf("got %v", err)
	}
	if !strings.Contains(f.calls[0], "up -d --no-build --wait --wait-timeout 30") {
		t.Fatal(f.calls[0])
	}
}

func TestLogs(t *testing.T) {
	f := &fake{resp: func([]string) (Output, error) { return Output{}, nil }}
	var got LogLine
	err := NewClient(f, "docker", t.TempDir()).Logs(context.Background(), dep(), LogOptions{Tail: 10, Since: "5m", Service: "app", Follow: true}, func(l LogLine) { got = l })
	if err != nil {
		t.Fatal(err)
	}
	if got.Service != "app" || got.TS != "2024-05-01T10:00:00.5Z" || got.Line != "hola | mundo" {
		t.Fatalf("%+v", got)
	}
	if !strings.HasSuffix(f.calls[0], "-f -- app") {
		t.Fatal(f.calls[0])
	}
	for _, o := range []LogOptions{{Tail: -1}, {Tail: 99999}, {Since: "ayer"}, {Service: "--rm"}, {Service: "a b"}} {
		if ValidateLogOptions(o) == nil {
			t.Errorf("%+v debería ser inválido", o)
		}
	}
}
