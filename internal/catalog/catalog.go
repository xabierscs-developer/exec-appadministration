// Package catalog carga y valida apps/*/app.yaml de app-hub. Es la única fuente de
// proyectos, ficheros, imágenes y capacidades que el executor acepta.
package catalog

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

var (
	idRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	envRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`)
	projectRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	varRe     = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,127}$`)
	repoRe    = regexp.MustCompile(`^[a-z0-9]+([._-][a-z0-9]+)*(:[0-9]+)?(/[a-z0-9]+([._-][a-z0-9]+)*)+$`)
	svcRe     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)
)

var knownCapabilities = map[string]bool{"pause": true}

type Image struct {
	Repo     string `yaml:"repo" json:"repo"`
	Variable string `yaml:"variable" json:"variable"`
}

type Health struct {
	Services       []string `yaml:"services" json:"services"`
	TimeoutSeconds int      `yaml:"timeoutSeconds" json:"timeoutSeconds"`
}

type Env struct {
	Project      string   `yaml:"project" json:"project"`
	Dir          string   `yaml:"dir" json:"-"`
	Files        []string `yaml:"files" json:"-"`
	EnvFile      string   `yaml:"envFile" json:"-"`
	Autostart    bool     `yaml:"autostart" json:"autostart"`
	SelfManaged  bool     `yaml:"selfManaged" json:"selfManaged"`
	Capabilities []string `yaml:"capabilities" json:"capabilities"`
	Images       []Image  `yaml:"images" json:"images"`
	Health       Health   `yaml:"health" json:"health"`

	AbsDir string `yaml:"-" json:"-"`
}

type App struct {
	ID           string          `yaml:"id" json:"id"`
	Name         string          `yaml:"name" json:"name"`
	Repo         string          `yaml:"repo" json:"repo"`
	DependsOn    []string        `yaml:"dependsOn" json:"dependsOn"`
	Environments map[string]*Env `yaml:"environments" json:"environments"`

	Dir string `yaml:"-" json:"-"` // nombre del directorio en apps/ (puede diferir de id)
}

type Catalog struct {
	Apps    map[string]*App
	Sources map[string][]byte // directorio -> app.yaml original (para la instantanea)
}

// Deployment identifica "app:env".
type Deployment struct {
	ID      string
	App     *App
	EnvName string
	Env     *Env
}

func (e *Env) HasCapability(c string) bool {
	for _, x := range e.Capabilities {
		if x == c {
			return true
		}
	}
	return false
}

func (e *Env) ImageByRepo(repo string) (Image, bool) {
	for _, i := range e.Images {
		if i.Repo == repo {
			return i, true
		}
	}
	return Image{}, false
}

// ReadSources lee root/apps/*/app.yaml (clave: nombre del directorio).
func ReadSources(root string) (map[string][]byte, error) {
	files, err := filepath.Glob(filepath.Join(root, "apps", "*", "app.yaml"))
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	src := map[string][]byte{}
	var errs []error
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		src[filepath.Base(filepath.Dir(f))] = b
	}
	return src, errors.Join(errs...)
}

// Load lee root/apps/*/app.yaml. Devuelve error agregando todos los problemas.
func Load(root string) (*Catalog, error) {
	src, rerr := ReadSources(root)
	c, err := Parse(root, src)
	if rerr != nil || err != nil {
		return nil, errors.Join(rerr, err)
	}
	return c, nil
}

// Parse construye y valida el catalogo a partir de los app.yaml (clave: directorio bajo root/apps).
// El id puede diferir del nombre del directorio (p. ej. libreria en apps/libreria-punto-aparte).
func Parse(root string, src map[string][]byte) (*Catalog, error) {
	dirs := make([]string, 0, len(src))
	for d := range src {
		dirs = append(dirs, d)
	}
	sort.Strings(dirs)
	c := &Catalog{Apps: map[string]*App{}, Sources: src}
	var errs []error
	for _, dirName := range dirs {
		f := filepath.Join(root, "apps", dirName, "app.yaml")
		var a App
		dec := yaml.NewDecoder(bytes.NewReader(src[dirName]))
		dec.KnownFields(true)
		if err := dec.Decode(&a); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", f, err))
			continue
		}
		if _, dup := c.Apps[a.ID]; dup {
			errs = append(errs, fmt.Errorf("%s: id duplicado %q", f, a.ID))
			continue
		}
		a.Dir = dirName
		appDir := filepath.Dir(f)
		for _, e := range a.Environments {
			if e != nil {
				e.AbsDir = filepath.Join(appDir, filepath.FromSlash(orDot(e.Dir)))
			}
		}
		c.Apps[a.ID] = &a
	}
	if err := c.validate(); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

type snapshot struct {
	Files map[string]string `json:"files"`
}

// Snapshot serializa los app.yaml del catalogo valido para poder arrancar si el hub se corrompe despues.
func (c *Catalog) Snapshot() ([]byte, error) {
	s := snapshot{Files: map[string]string{}}
	for k, v := range c.Sources {
		s.Files[k] = string(v)
	}
	return json.Marshal(s)
}

// LoadSnapshot reconstruye (y revalida) un catalogo desde Snapshot.
func LoadSnapshot(root string, b []byte) (*Catalog, error) {
	var s snapshot
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	src := map[string][]byte{}
	for k, v := range s.Files {
		if !idRe.MatchString(k) {
			return nil, errors.New("instantanea con directorio invalido")
		}
		src[k] = []byte(v)
	}
	return Parse(root, src)
}

func orDot(s string) string {
	if s == "" {
		return "."
	}
	return s
}

// safeRel exige una ruta relativa sin escapar de su base.
func safeRel(p string) bool {
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, `\`) || strings.Contains(p, ":") {
		return false
	}
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return false
		}
	}
	return true
}

func (c *Catalog) validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	projects := map[string]string{}
	for _, id := range c.AppIDs() {
		a := c.Apps[id]
		if !idRe.MatchString(a.ID) {
			bad("app %q: id inválido", a.ID)
		}
		if a.Name == "" {
			bad("app %s: name vacío", id)
		}
		if a.Repo == "" {
			bad("app %s: repo vacío", id)
		}
		for _, d := range a.DependsOn {
			if _, ok := c.Apps[d]; !ok {
				bad("app %s: dependsOn desconocido %q", id, d)
			}
		}
		if len(a.Environments) == 0 {
			bad("app %s: sin entornos", id)
		}
		for name, e := range a.Environments {
			p := fmt.Sprintf("app %s env %s", id, name)
			if e == nil {
				bad("%s: vacío", p)
				continue
			}
			if !envRe.MatchString(name) {
				bad("%s: nombre de entorno inválido", p)
			}
			if !projectRe.MatchString(e.Project) {
				bad("%s: project inválido %q", p, e.Project)
			} else if prev, dup := projects[e.Project]; dup {
				bad("%s: project %q duplicado con %s", p, e.Project, prev)
			} else {
				projects[e.Project] = p
			}
			if !safeRel(orDot(e.Dir)) && e.Dir != "." {
				bad("%s: dir inseguro %q", p, e.Dir)
			}
			if len(e.Files) == 0 {
				bad("%s: files vacío", p)
			}
			for _, f := range e.Files {
				if !safeRel(f) {
					bad("%s: fichero inseguro %q", p, f)
				}
			}
			if e.EnvFile != "" && !safeRel(e.EnvFile) {
				bad("%s: envFile inseguro %q", p, e.EnvFile)
			}
			for _, cp := range e.Capabilities {
				if !knownCapabilities[cp] {
					bad("%s: capability desconocida %q", p, cp)
				}
				if cp == "pause" && e.SelfManaged {
					bad("%s: selfManaged no admite la capability pause", p)
				}
			}
			vars := map[string]bool{}
			repos := map[string]bool{}
			for _, im := range e.Images {
				if !repoRe.MatchString(im.Repo) {
					bad("%s: repo de imagen inválido %q", p, im.Repo)
				}
				if !varRe.MatchString(im.Variable) {
					bad("%s: variable inválida %q", p, im.Variable)
				}
				if vars[im.Variable] || repos[im.Repo] {
					bad("%s: imagen duplicada %q", p, im.Repo)
				}
				vars[im.Variable], repos[im.Repo] = true, true
			}
			for _, s := range e.Health.Services {
				if !svcRe.MatchString(s) {
					bad("%s: servicio inválido %q", p, s)
				}
			}
			if e.Health.TimeoutSeconds < 0 || e.Health.TimeoutSeconds > 3600 {
				bad("%s: timeoutSeconds fuera de rango", p)
			}
			if e.Health.TimeoutSeconds == 0 {
				e.Health.TimeoutSeconds = 120
			}
		}
	}
	// ciclos en dependsOn
	state := map[string]int{}
	var visit func(string) bool
	visit = func(id string) bool {
		switch state[id] {
		case 1:
			return false
		case 2:
			return true
		}
		state[id] = 1
		if a := c.Apps[id]; a != nil {
			for _, d := range a.DependsOn {
				if !visit(d) {
					return false
				}
			}
		}
		state[id] = 2
		return true
	}
	for _, id := range c.AppIDs() {
		if !visit(id) {
			bad("ciclo en dependsOn que involucra a %s", id)
			break
		}
	}
	return errors.Join(errs...)
}

func (c *Catalog) AppIDs() []string {
	ids := make([]string, 0, len(c.Apps))
	for id := range c.Apps {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Deployment resuelve "app:env" contra el catálogo.
func (c *Catalog) Deployment(id string) (Deployment, bool) {
	app, env, ok := strings.Cut(id, ":")
	if !ok {
		return Deployment{}, false
	}
	a := c.Apps[app]
	if a == nil {
		return Deployment{}, false
	}
	e := a.Environments[env]
	if e == nil {
		return Deployment{}, false
	}
	return Deployment{ID: id, App: a, EnvName: env, Env: e}, true
}

// All devuelve todos los despliegues ordenados.
func (c *Catalog) All() []Deployment {
	var out []Deployment
	for _, id := range c.AppIDs() {
		a := c.Apps[id]
		names := make([]string, 0, len(a.Environments))
		for n := range a.Environments {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			out = append(out, Deployment{ID: id + ":" + n, App: a, EnvName: n, Env: a.Environments[n]})
		}
	}
	return out
}

// StartOrder devuelve d precedido de sus dependencias (mismo entorno, si existe), dependencias primero.
func (c *Catalog) StartOrder(d Deployment) []Deployment {
	var out []Deployment
	seen := map[string]bool{}
	var walk func(Deployment)
	walk = func(x Deployment) {
		if seen[x.ID] {
			return
		}
		seen[x.ID] = true
		for _, dep := range x.App.DependsOn {
			if dd, ok := c.Deployment(dep + ":" + x.EnvName); ok {
				walk(dd)
			}
		}
		out = append(out, x)
	}
	walk(d)
	return out
}
