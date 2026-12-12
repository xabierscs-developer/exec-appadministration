// Package api expone la API HTTP v1 del executor.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"exec-appadministration/internal/auth"
	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/release"
	"exec-appadministration/internal/state"
)

type Server struct {
	Cat     *catalog.Catalog
	Compose *compose.Client
	Ops     *ops.Manager
	Release *release.Releaser
	State   *state.Store
	// Reload (opcional) vuelve a leer el catalogo; si falla se conserva el anterior.
	Reload      func() (*catalog.Catalog, error)
	Host        ops.HostOps
	Auth        *auth.Authenticator
	Log         *slog.Logger
	HwmonDir    string
	OpTimeout   time.Duration
	PullTimeout time.Duration
	logSem      chan struct{}
	cat         *atomic.Pointer[catalog.Catalog]
}

// cur devuelve el catalogo vigente.
func (s *Server) cur() *catalog.Catalog { return s.cat.Load() }

func NewServer(s Server, maxLogStreams int) *Server {
	if maxLogStreams < 1 {
		maxLogStreams = 8
	}
	s.logSem = make(chan struct{}, maxLogStreams)
	s.cat = new(atomic.Pointer[catalog.Catalog])
	s.cat.Store(s.Cat)
	return &s
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	protected := http.NewServeMux()
	protected.HandleFunc("GET /v1/catalog", s.catalog)
	protected.HandleFunc("POST /v1/catalog/reload", s.reload)
	protected.HandleFunc("GET /v1/deployments/{id}/status", s.status)
	protected.HandleFunc("POST /v1/deployments/{id}/actions", s.action)
	protected.HandleFunc("POST /v1/deployments/{id}/release", s.release(false))
	protected.HandleFunc("POST /v1/deployments/{id}/rollback", s.release(true))
	protected.HandleFunc("GET /v1/deployments/{id}/logs", s.logs)
	protected.HandleFunc("GET /v1/deployments/{id}/stats", s.stats)
	protected.HandleFunc("GET /v1/operations/{opId}", s.operation)
	protected.HandleFunc("POST /v1/host/operations", s.hostOp)
	protected.HandleFunc("GET /v1/host/info", s.hostInfo)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]string{"status": "ok"}) })
	mux.Handle("/", s.Auth.Middleware(protected))
	return s.accessLog(mux)
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(c int)           { r.code = c; r.ResponseWriter.WriteHeader(c) }
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// accessLog registra método, ruta y estado; nunca cabeceras ni cuerpos.
func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: 200}
		next.ServeHTTP(rec, r)
		s.Log.Info("http", "method", r.Method, "path", r.URL.Path, "status", rec.code, "ms", time.Since(start).Milliseconds())
	})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// writeErrCode anade un codigo estable legible por maquina.
func writeErrCode(w http.ResponseWriter, code int, errCode, msg string) {
	writeJSON(w, code, map[string]string{"error": msg, "code": errCode})
}

// composeErr traduce errores previos a docker (no de docker) a respuestas claras.
func composeErr(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, compose.ErrEnvFileMissing):
		writeErrCode(w, 409, "ENV_FILE_MISSING", err.Error())
		return true
	case errors.Is(err, compose.ErrSelfManaged):
		writeErrCode(w, 409, "SELF_MANAGED", err.Error())
		return true
	}
	return false
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeErr(w, 400, "cuerpo JSON inválido")
		return false
	}
	if dec.More() {
		writeErr(w, 400, "cuerpo JSON inválido")
		return false
	}
	return true
}

func (s *Server) deployment(w http.ResponseWriter, r *http.Request) (catalog.Deployment, bool) {
	d, ok := s.cur().Deployment(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "despliegue desconocido")
	}
	return d, ok
}

func (s *Server) catalog(w http.ResponseWriter, r *http.Request) {
	type appOut struct {
		ID           string                  `json:"id"`
		Name         string                  `json:"name"`
		Repo         string                  `json:"repo"`
		DependsOn    []string                `json:"dependsOn"`
		Environments map[string]*catalog.Env `json:"environments"`
	}
	apps := []appOut{}
	cat := s.cur()
	for _, id := range cat.AppIDs() {
		a := cat.Apps[id]
		dep := a.DependsOn
		if dep == nil {
			dep = []string{}
		}
		apps = append(apps, appOut{a.ID, a.Name, a.Repo, dep, a.Environments})
	}
	writeJSON(w, 200, map[string]any{"apps": apps, "hostOperations": ops.HostOpNames, "actions": allActions})
}

var allActions = []string{"start", "stop", "restart", "shutdown", "pause", "unpause"}

func (s *Server) status(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	st, err := s.Compose.Status(r.Context(), d)
	if err != nil {
		if composeErr(w, err) {
			return
		}
		s.Log.Error("status", "deployment", d.ID, "err", err.Error())
		writeErr(w, 502, "no se pudo consultar docker")
		return
	}
	comps := map[string]state.Component{}
	if s.State != nil {
		comps = s.State.Get(d.ID)
	}
	writeJSON(w, 200, struct {
		compose.Status
		SelfManaged bool                       `json:"selfManaged"`
		Components  map[string]state.Component `json:"components"`
	}{st, d.Env.SelfManaged, comps})
}

type actionReq struct {
	Action    string `json:"action"`
	RequestID string `json:"requestId"`
}

func (s *Server) submit(w http.ResponseWriter, scope, requestID, fp, lock string, timeout time.Duration, fn ops.Func) {
	op, created, err := s.Ops.Submit(scope, requestID, fp, lock, timeout, fn)
	if errors.Is(err, ops.ErrConflict) {
		writeErr(w, 409, err.Error())
		return
	}
	if err != nil {
		writeErr(w, 500, "error interno")
		return
	}
	_ = created
	writeJSON(w, 202, map[string]string{"operationId": op.ID})
}

func (s *Server) action(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	var req actionReq
	if !decode(w, r, &req) {
		return
	}
	valid := false
	for _, a := range allActions {
		valid = valid || a == req.Action
	}
	if !valid {
		writeErr(w, 400, "acción no permitida")
		return
	}
	if !ops.ValidRequestID(req.RequestID) {
		writeErr(w, 400, "requestId inválido")
		return
	}
	if d.Env.SelfManaged {
		writeErrCode(w, 409, "SELF_MANAGED", "despliegue selfManaged: la plataforma no se detiene/reinicia/pausa a si misma; solo release/rollback")
		return
	}
	if (req.Action == "pause" || req.Action == "unpause") && !d.Env.HasCapability("pause") {
		writeErr(w, 422, "el entorno no soporta pause")
		return
	}
	targets := []catalog.Deployment{d}
	if req.Action == "start" {
		targets = nil
		for _, t := range s.cur().StartOrder(d) {
			if !t.Env.SelfManaged {
				targets = append(targets, t)
			}
		}
	}
	timeout := s.OpTimeout
	for _, t := range targets {
		timeout += time.Duration(t.Env.Health.TimeoutSeconds) * time.Second
	}
	s.submit(w, d.ID, req.RequestID, "action:"+req.Action, d.ID, timeout, func(ctx opsCtx) (ops.Result, error) {
		for _, t := range targets {
			if err := s.Compose.Action(ctx, t, req.Action); err != nil {
				return ops.Result{Message: fmt.Sprintf("%s falló en %s", req.Action, t.ID)}, err
			}
		}
		return ops.Result{Message: req.Action + " completado"}, nil
	})
}

type releaseReq struct {
	Image     string `json:"image"`
	RequestID string `json:"requestId"`
}

func (s *Server) release(rollback bool) http.HandlerFunc {
	kind := "release"
	if rollback {
		kind = "rollback"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		d, ok := s.deployment(w, r)
		if !ok {
			return
		}
		var req releaseReq
		if !decode(w, r, &req) {
			return
		}
		if !ops.ValidRequestID(req.RequestID) {
			writeErr(w, 400, "requestId inválido")
			return
		}
		if _, _, err := release.ParseImage(d, req.Image); err != nil {
			writeErr(w, 422, err.Error())
			return
		}
		h := time.Duration(d.Env.Health.TimeoutSeconds) * time.Second
		timeout := s.PullTimeout + 2*h + 2*time.Minute
		s.submit(w, d.ID, req.RequestID, kind+":"+req.Image, d.ID, timeout, func(ctx opsCtx) (ops.Result, error) {
			return s.Release.Apply(ctx, d, req.Image, kind)
		})
	}
}

// reload relee el catalogo sin reiniciar; ante error conserva el vigente.
func (s *Server) reload(w http.ResponseWriter, r *http.Request) {
	if s.Reload == nil {
		writeErrCode(w, 501, "RELOAD_UNAVAILABLE", "recarga no configurada")
		return
	}
	c, err := s.Reload()
	if err != nil {
		s.Log.Warn("catalog reload rechazado", "err", err.Error())
		writeErrCode(w, 422, "CATALOG_INVALID", "catalogo invalido, se conserva el anterior: "+err.Error())
		return
	}
	s.cat.Store(c)
	s.Log.Info("catalog reload", "apps", len(c.Apps), "deployments", len(c.All()))
	writeJSON(w, 200, map[string]int{"apps": len(c.Apps), "deployments": len(c.All())})
}

func (s *Server) operation(w http.ResponseWriter, r *http.Request) {
	op, ok := s.Ops.Get(r.PathValue("opId"))
	if !ok {
		writeErr(w, 404, "operación desconocida")
		return
	}
	writeJSON(w, 200, op)
}

type hostReq struct {
	Op        string `json:"op"`
	RequestID string `json:"requestId"`
}

func (s *Server) hostOp(w http.ResponseWriter, r *http.Request) {
	var req hostReq
	if !decode(w, r, &req) {
		return
	}
	if !ops.ValidHostOp(req.Op) {
		writeErr(w, 400, "operación de host no permitida")
		return
	}
	if !ops.ValidRequestID(req.RequestID) {
		writeErr(w, 400, "requestId inválido")
		return
	}
	s.submit(w, "host", req.RequestID, "host:"+req.Op, "host", 30*time.Second, func(ctx opsCtx) (ops.Result, error) {
		if err := s.Host.Trigger(ctx, req.Op, req.RequestID); err != nil {
			return ops.Result{}, err
		}
		return ops.Result{Message: req.Op + " solicitada al host"}, nil
	})
}

func (s *Server) stats(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	st, err := s.Compose.Stats(r.Context(), d)
	if err != nil {
		if composeErr(w, err) {
			return
		}
		s.Log.Error("stats", "deployment", d.ID, "err", err.Error())
		writeErr(w, 502, "no se pudo consultar docker")
		return
	}
	writeJSON(w, 200, map[string]any{"services": st})
}

func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	o := compose.LogOptions{Tail: 100, Since: q.Get("since"), Service: q.Get("service"), Follow: q.Get("follow") == "true"}
	if t := q.Get("tail"); t != "" {
		n, err := strconv.Atoi(t)
		if err != nil {
			writeErr(w, 400, "tail inválido")
			return
		}
		o.Tail = n
	}
	if err := compose.ValidateLogOptions(o); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if _, err := s.Compose.EnvFile(d); err != nil {
		composeErr(w, err)
		return
	}
	select {
	case s.logSem <- struct{}{}:
		defer func() { <-s.logSem }()
	default:
		writeErr(w, 429, "demasiados streams de logs simultáneos")
		return
	}
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	_ = rc.Flush()
	err := s.Compose.Logs(r.Context(), d, o, func(l compose.LogLine) {
		b, _ := json.Marshal(l)
		_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
		_ = rc.Flush()
	})
	if err != nil && r.Context().Err() == nil {
		b, _ := json.Marshal(map[string]string{"error": "el stream de logs terminó con error"})
		_, _ = io.WriteString(w, "event: error\ndata: "+string(b)+"\n\n")
		_ = rc.Flush()
	}
}
