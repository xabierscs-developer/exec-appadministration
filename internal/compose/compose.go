// Package compose traduce operaciones de lista cerrada a invocaciones `docker compose` / `docker`
// con argumentos fijos (sin shell). Todo identificador procede del catálogo ya validado.
package compose

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/state"
)

type Client struct {
	R         CommandRunner
	Bin       string // "docker"
	ImagesDir string // /var/lib/executor/images
	// SecretsDir (opcional): si existe <SecretsDir>/<env>/<app>/.env tiene prioridad sobre el envFile del hub
	// (mismo criterio que platform-up.sh). El hub se monta read-only y puede no traer .env.pro/.env.pre.
	SecretsDir string
}

// ErrEnvFileMissing indica que el entorno declara envFile y no existe en ningun sitio.
var ErrEnvFileMissing = errors.New("falta el fichero de entorno")

// ErrSelfManaged: la plataforma no se detiene/reinicia a si misma por la API normal.
var ErrSelfManaged = errors.New("despliegue selfManaged: solo release/rollback")

// EnvFile resuelve el fichero de entorno de un despliegue ("" si no declara envFile).
func (c *Client) EnvFile(d catalog.Deployment) (string, error) {
	e := d.Env
	if e.EnvFile == "" {
		return "", nil
	}
	var cands []string
	if c.SecretsDir != "" {
		for _, app := range []string{d.App.ID, d.App.Dir} {
			if app != "" {
				cands = append(cands, filepath.Join(c.SecretsDir, d.EnvName, app, ".env"))
			}
		}
	}
	cands = append(cands, filepath.Join(e.AbsDir, filepath.FromSlash(e.EnvFile)))
	for _, p := range cands {
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w de %s (%s): crea %s (o %s en secretos); el hub es de solo lectura y solo trae *.example",
		ErrEnvFileMissing, d.ID, e.EnvFile, cands[len(cands)-1], cands[0])
}

func NewClient(r CommandRunner, bin, imagesDir string) *Client {
	if bin == "" {
		bin = "docker"
	}
	return &Client{R: r, Bin: bin, ImagesDir: imagesDir}
}

func (c *Client) OverridePath(project string) string {
	return filepath.Join(c.ImagesDir, project+".env")
}

// base construye: compose -p <project> --project-directory <dir> -f ... --env-file envFile [--env-file override]
func (c *Client) base(d catalog.Deployment) ([]string, error) {
	e := d.Env
	a := []string{"compose", "-p", e.Project, "--project-directory", e.AbsDir}
	for _, f := range e.Files {
		a = append(a, "-f", filepath.Join(e.AbsDir, filepath.FromSlash(f)))
	}
	ef, err := c.EnvFile(d)
	if err != nil {
		return nil, err
	}
	if ef != "" {
		a = append(a, "--env-file", ef)
	}
	if _, err := os.Stat(c.OverridePath(e.Project)); err == nil {
		a = append(a, "--env-file", c.OverridePath(e.Project))
	}
	return a, nil
}

func (c *Client) compose(ctx context.Context, d catalog.Deployment, args ...string) (Output, error) {
	b, err := c.base(d)
	if err != nil {
		return Output{}, err
	}
	out, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: append(b, args...)})
	if err != nil {
		return out, &CmdError{Op: args[0], Err: err, Stderr: string(out.Stderr)}
	}
	return out, nil
}

type CmdError struct {
	Op     string
	Err    error
	Stderr string
}

func (e *CmdError) Error() string {
	s := strings.TrimSpace(e.Stderr)
	if len(s) > 500 {
		s = s[len(s)-500:]
	}
	if s == "" {
		return fmt.Sprintf("%s: %v", e.Op, e.Err)
	}
	return fmt.Sprintf("%s: %v: %s", e.Op, e.Err, s)
}
func (e *CmdError) Unwrap() error { return e.Err }

// Up ejecuta `up -d --no-build --wait`.
func (c *Client) Up(ctx context.Context, d catalog.Deployment) error {
	_, err := c.compose(ctx, d, "up", "-d", "--no-build", "--wait", "--wait-timeout", strconv.Itoa(d.Env.Health.TimeoutSeconds))
	return err
}

var ErrNoCapability = errors.New("capacidad no soportada por el entorno")

// Action: stop|restart|shutdown|pause|unpause (start se gestiona con Up por el llamador).
func (c *Client) Action(ctx context.Context, d catalog.Deployment, action string) error {
	if d.Env.SelfManaged {
		return ErrSelfManaged
	}
	var args []string
	switch action {
	case "start":
		return c.Up(ctx, d)
	case "stop":
		args = []string{"stop"}
	case "restart":
		args = []string{"restart"}
	case "shutdown":
		args = []string{"down", "--remove-orphans"}
	case "pause", "unpause":
		if !d.Env.HasCapability("pause") {
			return ErrNoCapability
		}
		args = []string{action}
	default:
		return fmt.Errorf("acción no permitida: %q", action)
	}
	_, err := c.compose(ctx, d, args...)
	return err
}

// WriteOverride genera el env-file con las variables de imagen (escritura atómica).
func (c *Client) WriteOverride(project string, vars map[string]string) error {
	var b bytes.Buffer
	b.WriteString("# generado por executor; no editar\n")
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "%s=%s\n", k, vars[k])
	}
	return state.WriteFileAtomic(c.OverridePath(project), b.Bytes(), 0o640)
}

// Pull descarga una imagen (ya validada) con docker pull.
func (c *Client) Pull(ctx context.Context, image string) error {
	out, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: []string{"pull", image}})
	if err != nil {
		return &CmdError{Op: "pull", Err: err, Stderr: string(out.Stderr)}
	}
	return nil
}

// Login hace docker login con la contraseña por stdin (nunca por argumentos).
func (c *Client) Login(ctx context.Context, registry, user, token string) error {
	out, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: []string{"login", registry, "-u", user, "--password-stdin"}, Stdin: token})
	if err != nil {
		return &CmdError{Op: "login", Err: err, Stderr: strings.ReplaceAll(string(out.Stderr), token, "***")}
	}
	return nil
}

// ---- estado ----

type ServiceStatus struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	Health      string `json:"health"`
	Image       string `json:"image"`
	ImageDigest string `json:"imageDigest"`
	StartedAt   string `json:"startedAt"`
	Restarts    int    `json:"restarts"`
}

type Status struct {
	State    string          `json:"state"`
	Services []ServiceStatus `json:"services"`
}

type psEntry struct {
	ID      string `json:"ID"`
	Service string `json:"Service"`
	Name    string `json:"Name"`
}

// parseJSONLines acepta tanto NDJSON como un array JSON (según versión de compose).
func parseJSONLines[T any](b []byte) ([]T, error) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return nil, nil
	}
	if b[0] == '[' {
		var out []T
		return out, json.Unmarshal(b, &out)
	}
	var out []T
	for _, ln := range bytes.Split(b, []byte("\n")) {
		ln = bytes.TrimSpace(ln)
		if len(ln) == 0 {
			continue
		}
		var v T
		if err := json.Unmarshal(ln, &v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}

func (c *Client) ps(ctx context.Context, d catalog.Deployment) ([]psEntry, error) {
	out, err := c.compose(ctx, d, "ps", "-a", "--format", "json")
	if err != nil {
		return nil, err
	}
	return parseJSONLines[psEntry](out.Stdout)
}

type inspectData struct {
	ID     string `json:"Id"`
	Image  string `json:"Image"`
	Config struct {
		Image string `json:"Image"`
	} `json:"Config"`
	RestartCount int `json:"RestartCount"`
	State        struct {
		Status    string `json:"Status"`
		Paused    bool   `json:"Paused"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

type imageInspect struct {
	ID          string   `json:"Id"`
	RepoDigests []string `json:"RepoDigests"`
}

func (c *Client) Status(ctx context.Context, d catalog.Deployment) (Status, error) {
	entries, err := c.ps(ctx, d)
	if err != nil {
		return Status{}, err
	}
	if len(entries) == 0 {
		return Status{State: "missing", Services: []ServiceStatus{}}, nil
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	out, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: append([]string{"inspect", "--type", "container"}, ids...)})
	if err != nil {
		return Status{}, &CmdError{Op: "inspect", Err: err, Stderr: string(out.Stderr)}
	}
	var insp []inspectData
	if err := json.Unmarshal(out.Stdout, &insp); err != nil {
		return Status{}, err
	}
	imgIDs := []string{}
	seen := map[string]bool{}
	for _, i := range insp {
		if !seen[i.Image] {
			seen[i.Image] = true
			imgIDs = append(imgIDs, i.Image)
		}
	}
	digests := map[string][]string{}
	if len(imgIDs) > 0 {
		if o2, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: append([]string{"image", "inspect"}, imgIDs...)}); err == nil {
			var ii []imageInspect
			if json.Unmarshal(o2.Stdout, &ii) == nil {
				for _, x := range ii {
					digests[x.ID] = x.RepoDigests
				}
			}
		}
	}
	svcOf := func(id string) string {
		for _, e := range entries {
			if e.ID != "" && (strings.HasPrefix(id, e.ID) || strings.HasPrefix(e.ID, id)) {
				return e.Service
			}
		}
		return ""
	}
	st := Status{Services: []ServiceStatus{}}
	for _, i := range insp {
		s := ServiceStatus{Name: svcOf(i.ID), State: i.State.Status, Health: "none", Image: i.Config.Image, StartedAt: i.State.StartedAt, Restarts: i.RestartCount}
		if i.State.Paused {
			s.State = "paused"
		}
		if i.State.Health != nil && i.State.Health.Status != "" {
			s.Health = i.State.Health.Status
		}
		s.ImageDigest = pickDigest(i.Config.Image, digests[i.Image])
		st.Services = append(st.Services, s)
	}
	st.State = aggregate(st.Services, d.Env.Health.Services)
	return st, nil
}

func pickDigest(image string, repoDigests []string) string {
	repo, _, _ := strings.Cut(image, "@")
	repo = strings.TrimSuffix(repo, ":"+tagOf(repo))
	for _, rd := range repoDigests {
		if r, dg, ok := strings.Cut(rd, "@"); ok && strings.HasSuffix(r, repo) {
			return dg
		}
	}
	if _, dg, ok := strings.Cut(image, "@"); ok {
		return dg
	}
	if len(repoDigests) > 0 {
		_, dg, _ := strings.Cut(repoDigests[0], "@")
		return dg
	}
	return ""
}

func tagOf(ref string) string {
	i := strings.LastIndex(ref, ":")
	if i < 0 || strings.Contains(ref[i:], "/") {
		return "\x00"
	}
	return ref[i+1:]
}

func aggregate(svcs []ServiceStatus, relevant []string) string {
	want := map[string]bool{}
	for _, r := range relevant {
		want[r] = true
	}
	var rel []ServiceStatus
	for _, s := range svcs {
		if len(want) == 0 || want[s.Name] {
			rel = append(rel, s)
		}
	}
	if len(rel) == 0 {
		return "missing"
	}
	var ok, paused, stopped, bad int
	for _, s := range rel {
		switch {
		case s.State == "paused":
			paused++
		case s.State == "running" && (s.Health == "none" || s.Health == "healthy"):
			ok++
		case s.State == "exited" || s.State == "created" || s.State == "dead":
			stopped++
		default:
			bad++
		}
	}
	missingSome := len(want) > len(rel)
	switch {
	case paused == len(rel) && !missingSome:
		return "paused"
	case ok == len(rel) && !missingSome:
		return "running"
	case stopped == len(rel):
		return "stopped"
	}
	return "degraded"
}

// ---- logs ----

type LogOptions struct {
	Tail    int
	Since   string
	Service string
	Follow  bool
}

type LogLine struct {
	TS      string `json:"ts"`
	Service string `json:"service"`
	Stream  string `json:"stream"`
	Line    string `json:"line"`
}

var (
	svcNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
	replicaRe = regexp.MustCompile(`-\d+$`)
)

// ValidateLogOptions valida tail/since/service antes de construir ningún comando.
func ValidateLogOptions(o LogOptions) error {
	if o.Tail < 0 || o.Tail > 5000 {
		return errors.New("tail fuera de rango (0-5000)")
	}
	if o.Since != "" {
		if _, err := time.ParseDuration(o.Since); err != nil {
			if _, err2 := time.Parse(time.RFC3339, o.Since); err2 != nil {
				return errors.New("since debe ser duración (10m) o RFC3339")
			}
		}
	}
	if o.Service != "" && !svcNameRe.MatchString(o.Service) {
		return errors.New("service inválido")
	}
	return nil
}

func (c *Client) Logs(ctx context.Context, d catalog.Deployment, o LogOptions, emit func(LogLine)) error {
	if err := ValidateLogOptions(o); err != nil {
		return err
	}
	b, err := c.base(d)
	if err != nil {
		return err
	}
	args := append(b, "logs", "--no-color", "--timestamps", "-n", strconv.Itoa(o.Tail))
	if o.Since != "" {
		args = append(args, "--since", o.Since)
	}
	if o.Follow {
		args = append(args, "-f")
	}
	if o.Service != "" {
		args = append(args, "--", o.Service)
	}
	return c.R.Stream(ctx, Cmd{Name: c.Bin, Args: args}, func(line string) { emit(ParseLogLine(line)) })
}

// ParseLogLine interpreta "svc-1  | 2024-01-01T00:00:00Z mensaje".
func ParseLogLine(line string) LogLine {
	ll := LogLine{Stream: "stdout", Line: line}
	pre, rest, ok := strings.Cut(line, "|")
	if !ok {
		return ll
	}
	ll.Service = replicaRe.ReplaceAllString(strings.TrimSpace(pre), "")
	rest = strings.TrimPrefix(rest, " ")
	if ts, msg, ok := strings.Cut(rest, " "); ok {
		if _, err := time.Parse(time.RFC3339Nano, ts); err == nil {
			ll.TS, rest = ts, msg
		}
	}
	ll.Line = rest
	return ll
}

// ---- stats ----

type ServiceStats struct {
	Service  string `json:"service"`
	CPU      string `json:"cpu"`
	MemUsage string `json:"memUsage"`
	MemPerc  string `json:"memPercent"`
	NetIO    string `json:"netIO"`
	BlockIO  string `json:"blockIO"`
}

type statsEntry struct {
	ID       string `json:"ID"`
	CPUPerc  string `json:"CPUPerc"`
	MemUsage string `json:"MemUsage"`
	MemPerc  string `json:"MemPerc"`
	NetIO    string `json:"NetIO"`
	BlockIO  string `json:"BlockIO"`
}

func (c *Client) Stats(ctx context.Context, d catalog.Deployment) ([]ServiceStats, error) {
	entries, err := c.ps(ctx, d)
	if err != nil {
		return nil, err
	}
	res := []ServiceStats{}
	if len(entries) == 0 {
		return res, nil
	}
	args := []string{"stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"}
	for _, e := range entries {
		args = append(args, e.ID)
	}
	out, err := c.R.Run(ctx, Cmd{Name: c.Bin, Args: args})
	if err != nil {
		return nil, &CmdError{Op: "stats", Err: err, Stderr: string(out.Stderr)}
	}
	rows, err := parseJSONLines[statsEntry](out.Stdout)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		svc := ""
		for _, e := range entries {
			if strings.HasPrefix(e.ID, r.ID) || strings.HasPrefix(r.ID, e.ID) {
				svc = e.Service
			}
		}
		res = append(res, ServiceStats{Service: svc, CPU: r.CPUPerc, MemUsage: r.MemUsage, MemPerc: r.MemPerc, NetIO: r.NetIO, BlockIO: r.BlockIO})
	}
	return res, nil
}
