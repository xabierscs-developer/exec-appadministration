package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"exec-appadministration/internal/api"
	"exec-appadministration/internal/auth"
	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/release"
	"exec-appadministration/internal/state"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("fatal", "err", err.Error())
		os.Exit(1)
	}
}

// loadCatalog lee y valida el hub; si es valido guarda una instantanea.
func loadCatalog(log *slog.Logger, hubRoot, snapPath string) (*catalog.Catalog, error) {
	c, err := catalog.Load(hubRoot)
	if err != nil {
		return nil, err
	}
	if b, err := c.Snapshot(); err == nil {
		if err := state.WriteFileAtomic(snapPath, b, 0o640); err != nil {
			log.Warn("no se pudo guardar la instantanea del catalogo", "err", err.Error())
		}
	}
	return c, nil
}

// loadStartupCatalog: si el hub es invalido y hay una instantanea valida previa, arranca con ella;
// sin instantanea (primer arranque) falla con el error agregado.
func loadStartupCatalog(log *slog.Logger, hubRoot, snapPath string) (*catalog.Catalog, error) {
	c, err := loadCatalog(log, hubRoot, snapPath)
	if err == nil {
		return c, nil
	}
	b, rerr := os.ReadFile(snapPath)
	if rerr != nil {
		return nil, fmt.Errorf("catalogo invalido en %s y sin catalogo previo valido: %w", hubRoot, err)
	}
	c, serr := catalog.LoadSnapshot(hubRoot, b)
	if serr != nil {
		return nil, fmt.Errorf("catalogo invalido (%v) y la instantanea previa tambien: %w", err, serr)
	}
	log.Warn("catalogo del hub invalido: se usa el ultimo catalogo valido; corrige app.yaml y llama a POST /v1/catalog/reload", "err", err.Error())
	return c, nil
}

func run(log *slog.Logger) error {
	tokenFile := os.Getenv("EXECUTOR_TOKEN_FILE")
	hubRoot := os.Getenv("EXECUTOR_HUB_ROOT")
	if tokenFile == "" || hubRoot == "" {
		return errors.New("EXECUTOR_TOKEN_FILE y EXECUTOR_HUB_ROOT son obligatorias")
	}
	au, err := auth.FromFile(tokenFile)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	stateDir := env("EXECUTOR_STATE_DIR", "/var/lib/executor")
	snapPath := filepath.Join(stateDir, "catalog.last-good.json")
	cat, err := loadStartupCatalog(log, hubRoot, snapPath)
	if err != nil {
		return err
	}
	st, err := state.Open(filepath.Join(stateDir, "state.json"))
	if err != nil {
		return fmt.Errorf("estado: %w", err)
	}
	opTimeout := time.Duration(envInt("EXECUTOR_OP_TIMEOUT_SECONDS", 300)) * time.Second
	pullTimeout := time.Duration(envInt("EXECUTOR_PULL_TIMEOUT_SECONDS", 600)) * time.Second

	runner := compose.ExecRunner{ExtraEnv: []string{"DOCKER_CONFIG=" + env("EXECUTOR_DOCKER_CONFIG", "/tmp/docker-config")}}
	cl := compose.NewClient(runner, env("EXECUTOR_DOCKER_BIN", "docker"), filepath.Join(stateDir, "images"))
	cl.SecretsDir = env("EXECUTOR_SECRETS_DIR", "/srv/secrets")
	if err := os.MkdirAll(cl.ImagesDir, 0o750); err != nil {
		return err
	}
	rel := &release.Releaser{Compose: cl, State: st, PullTimeout: pullTimeout,
		Creds: release.Credentials{Registry: env("EXECUTOR_REGISTRY", "ghcr.io"), File: os.Getenv("EXECUTOR_REGISTRY_CREDENTIALS_FILE")}}

	mgr := ops.NewManager(envInt("EXECUTOR_MAX_CONCURRENT_OPS", 4), 24*time.Hour)
	mgr.Log = func(o ops.Operation, scope string) {
		log.Info("operation", "operationId", o.ID, "scope", scope, "state", o.State, "message", o.Message, "rolledBackTo", o.RolledBackTo)
	}
	srv := api.NewServer(api.Server{Cat: cat, Compose: cl, Ops: mgr, Release: rel, State: st,
		Reload: func() (*catalog.Catalog, error) { return loadCatalog(log, hubRoot, snapPath) },
		Host:   ops.SignalDir{Dir: env("EXECUTOR_HOST_OPS_DIR", "/run/platform-ops")}, Auth: au, Log: log,
		HwmonDir: env("EXECUTOR_HWMON_DIR", "/sys/class/hwmon"), OpTimeout: opTimeout, PullTimeout: pullTimeout},
		envInt("EXECUTOR_MAX_LOG_STREAMS", 8))

	if env("EXECUTOR_AUTOSTART", "false") == "true" {
		for _, d := range cat.All() {
			if !d.Env.Autostart || d.Env.SelfManaged {
				continue
			}
			d := d
			order := cat.StartOrder(d)
			_, _, _ = mgr.Submit(d.ID, "autostart-boot", "action:start", d.ID, opTimeout+time.Duration(len(order))*5*time.Minute, func(ctx context.Context) (ops.Result, error) {
				for _, t := range order {
					if err := cl.Up(ctx, t); err != nil {
						return ops.Result{Message: "autostart falló en " + t.ID}, err
					}
				}
				return ops.Result{Message: "autostart completado"}, nil
			})
		}
	}

	hs := &http.Server{Addr: env("EXECUTOR_ADDR", ":8091"), Handler: srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16 << 10}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sc, c := context.WithTimeout(context.Background(), 10*time.Second)
		defer c()
		_ = hs.Shutdown(sc)
	}()
	log.Info("executor iniciado", "addr", hs.Addr, "apps", len(cat.Apps), "deployments", len(cat.All()))
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	mgr.Close()
	return nil
}
