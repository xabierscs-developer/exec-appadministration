package release

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/state"
)

type fakeRunner struct {
	mu       sync.Mutex
	calls    []compose.Cmd
	failUp   int // nº de `up` que fallan (los primeros)
	failPull bool
	stdins   []string
}

func (f *fakeRunner) Run(_ context.Context, c compose.Cmd) (compose.Output, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c)
	f.stdins = append(f.stdins, c.Stdin)
	if len(c.Args) > 0 && c.Args[0] == "pull" && f.failPull {
		return compose.Output{Stderr: []byte("denied")}, errors.New("exit 1")
	}
	for _, a := range c.Args {
		if a == "up" && f.failUp > 0 {
			f.failUp--
			return compose.Output{Stderr: []byte("unhealthy")}, errors.New("exit 1")
		}
	}
	return compose.Output{}, nil
}
func (f *fakeRunner) Stream(context.Context, compose.Cmd, func(string)) error { return nil }

func (f *fakeRunner) joined() []string {
	var o []string
	for _, c := range f.calls {
		o = append(o, strings.Join(c.Args, " "))
	}
	return o
}

const repo = "ghcr.io/x/api"

var (
	img1 = repo + "@sha256:" + strings.Repeat("a", 64)
	img2 = repo + "@sha256:" + strings.Repeat("b", 64)
)

func setup(t *testing.T, fr *fakeRunner) (*Releaser, catalog.Deployment, string) {
	t.Helper()
	dir := t.TempDir()
	appDir := filepath.Join(dir, "hub", "apps", "a")
	_ = os.MkdirAll(appDir, 0o755)
	_ = os.WriteFile(filepath.Join(appDir, ".env.pro"), []byte("A=1\n"), 0o600)
	st, _ := state.Open(filepath.Join(dir, "state.json"))
	d := catalog.Deployment{ID: "a:pro", EnvName: "pro", App: &catalog.App{ID: "a"}, Env: &catalog.Env{
		Project: "a-pro", AbsDir: appDir, Files: []string{"compose.yaml"}, EnvFile: ".env.pro",
		Images: []catalog.Image{{Repo: repo, Variable: "API_IMAGE"}}, Health: catalog.Health{TimeoutSeconds: 5},
	}}
	cl := compose.NewClient(fr, "docker", filepath.Join(dir, "images"))
	return &Releaser{Compose: cl, State: st, PullTimeout: time.Second}, d, dir
}

func TestParseImage(t *testing.T) {
	_, d, _ := setup(t, &fakeRunner{})
	bad := []string{"ghcr.io/x/api:latest", repo + "@sha256:abc", "ghcr.io/evil/api@sha256:" + strings.Repeat("a", 64), "", repo + "@sha256:" + strings.Repeat("A", 64), "x; rm -rf /"}
	for _, b := range bad {
		if _, _, err := ParseImage(d, b); err == nil {
			t.Errorf("%q debería rechazarse", b)
		}
	}
	if _, dg, err := ParseImage(d, img1); err != nil || !strings.HasPrefix(dg, "sha256:") {
		t.Fatal(err)
	}
}

func TestReleaseSuccess(t *testing.T) {
	fr := &fakeRunner{}
	r, d, dir := setup(t, fr)
	res, err := r.Apply(context.Background(), d, img1, "release")
	if err != nil {
		t.Fatal(err, res)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "images", "a-pro.env"))
	if !strings.Contains(string(b), "API_IMAGE="+img1) {
		t.Fatalf("override: %s", b)
	}
	c := r.State.Get("a:pro")[repo]
	if c.Image != img1 || c.Previous != "" {
		t.Fatalf("estado: %+v", c)
	}
	j := strings.Join(fr.joined(), "\n")
	if !strings.Contains(j, "pull "+img1) || !strings.Contains(j, "up -d --no-build --wait") || !strings.Contains(j, "-p a-pro") {
		t.Fatalf("comandos: %s", j)
	}
	// segundo release: previous = img1, y el override se pasa tras el envFile
	if _, err := r.Apply(context.Background(), d, img2, "release"); err != nil {
		t.Fatal(err)
	}
	c = r.State.Get("a:pro")[repo]
	if c.Image != img2 || c.Previous != img1 {
		t.Fatalf("estado: %+v", c)
	}
	last := fr.joined()[len(fr.calls)-1]
	if strings.Index(last, ".env.pro") > strings.Index(last, "a-pro.env") {
		t.Fatalf("orden env-file: %s", last)
	}
}

func TestReleaseRollbackOnFailure(t *testing.T) {
	fr := &fakeRunner{}
	r, d, dir := setup(t, fr)
	if _, err := r.Apply(context.Background(), d, img1, "release"); err != nil {
		t.Fatal(err)
	}
	fr.failUp = 1 // falla el up de img2, la restauración funciona
	res, err := r.Apply(context.Background(), d, img2, "release")
	if err == nil {
		t.Fatal("esperaba fallo")
	}
	if res.RolledBackTo != img1 {
		t.Fatalf("rolledBackTo=%q", res.RolledBackTo)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "images", "a-pro.env"))
	if !strings.Contains(string(b), img1) || strings.Contains(string(b), img2) {
		t.Fatalf("override no restaurado: %s", b)
	}
	if c := r.State.Get("a:pro")[repo]; c.Image != img1 {
		t.Fatalf("estado cambió: %+v", c)
	}
}

func TestPullFailureLeavesNothing(t *testing.T) {
	fr := &fakeRunner{failPull: true}
	r, d, dir := setup(t, fr)
	if _, err := r.Apply(context.Background(), d, img1, "release"); err == nil {
		t.Fatal("esperaba error")
	}
	if _, err := os.Stat(filepath.Join(dir, "images", "a-pro.env")); err == nil {
		t.Fatal("no debería haber override")
	}
}

func TestRejectsBeforeAnyCommand(t *testing.T) {
	fr := &fakeRunner{}
	r, d, _ := setup(t, fr)
	if _, err := r.Apply(context.Background(), d, "ghcr.io/evil/x@sha256:"+strings.Repeat("a", 64), "release"); err == nil {
		t.Fatal("esperaba error")
	}
	if len(fr.calls) != 0 {
		t.Fatalf("no debía ejecutar comandos: %v", fr.joined())
	}
}

func TestLoginUsesStdin(t *testing.T) {
	fr := &fakeRunner{}
	r, d, dir := setup(t, fr)
	cf := filepath.Join(dir, "creds")
	_ = os.WriteFile(cf, []byte("bot:s3cr3t\n"), 0o600)
	r.Creds = Credentials{Registry: "ghcr.io", File: cf}
	if _, err := r.Apply(context.Background(), d, img1, "release"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(fr.joined(), " "), "s3cr3t") {
		t.Fatal("el secreto aparece en argumentos")
	}
	if fr.stdins[0] != "s3cr3t" {
		t.Fatalf("stdin=%q", fr.stdins[0])
	}
}
