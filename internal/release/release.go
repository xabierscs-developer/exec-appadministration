// Package release implementa release/rollback de imágenes por digest con restauración automática.
package release

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"exec-appadministration/internal/catalog"
	"exec-appadministration/internal/compose"
	"exec-appadministration/internal/ops"
	"exec-appadministration/internal/state"
)

var imageRe = regexp.MustCompile(`^([a-z0-9][a-z0-9./_:-]*)@(sha256:[a-f0-9]{64})$`)

// ParseImage valida "repo@sha256:..." contra las imágenes permitidas del entorno.
func ParseImage(d catalog.Deployment, image string) (catalog.Image, string, error) {
	m := imageRe.FindStringSubmatch(image)
	if m == nil {
		return catalog.Image{}, "", errors.New("la imagen debe tener la forma repo@sha256:<64 hex>")
	}
	img, ok := d.Env.ImageByRepo(m[1])
	if !ok {
		return catalog.Image{}, "", fmt.Errorf("repositorio de imagen no permitido para %s", d.ID)
	}
	return img, m[2], nil
}

type Credentials struct {
	Registry string
	File     string // contenido "usuario:token"
}

type Releaser struct {
	Compose     *compose.Client
	State       *state.Store
	Creds       Credentials
	PullTimeout time.Duration
}

func (r *Releaser) login(ctx context.Context) error {
	if r.Creds.File == "" {
		return nil
	}
	b, err := os.ReadFile(r.Creds.File)
	if err != nil {
		return fmt.Errorf("credenciales de registro ilegibles: %w", err)
	}
	user, token, ok := strings.Cut(strings.TrimSpace(string(b)), ":")
	if !ok || user == "" || token == "" {
		return errors.New("credenciales de registro con formato inválido (usuario:token)")
	}
	return r.Compose.Login(ctx, r.Creds.Registry, user, token)
}

func varsOf(d catalog.Deployment, comps map[string]state.Component) map[string]string {
	v := map[string]string{}
	for _, im := range d.Env.Images {
		if c, ok := comps[im.Repo]; ok && c.Image != "" {
			v[im.Variable] = c.Image
		}
	}
	return v
}

// Apply ejecuta release (o rollback; mismo flujo) de un componente. El llamador garantiza
// exclusión mutua por despliegue.
func (r *Releaser) Apply(ctx context.Context, d catalog.Deployment, image, kind string) (ops.Result, error) {
	img, digest, err := ParseImage(d, image)
	if err != nil {
		return ops.Result{}, err
	}
	if err := r.login(ctx); err != nil {
		return ops.Result{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, r.PullTimeout)
	err = r.Compose.Pull(pctx, image)
	cancel()
	if err != nil {
		return ops.Result{}, fmt.Errorf("pull falló: %w", err)
	}

	cur := r.State.Get(d.ID)
	next := map[string]state.Component{}
	for k, v := range cur {
		next[k] = v
	}
	old := cur[img.Repo]
	nc := state.Component{Image: image, Digest: digest, Previous: old.Image, PreviousDigest: old.Digest, UpdatedAt: time.Now().UTC().Format(time.RFC3339)}
	if old.Image == image { // re-release idéntico: conservar el previo real
		nc.Previous, nc.PreviousDigest = old.Previous, old.PreviousDigest
	}
	next[img.Repo] = nc

	if err := r.Compose.WriteOverride(d.Env.Project, varsOf(d, next)); err != nil {
		return ops.Result{}, fmt.Errorf("no se pudo escribir el override: %w", err)
	}
	upErr := r.Compose.Up(ctx, d)
	if upErr == nil {
		if err := r.State.Set(d.ID, img.Repo, nc); err != nil {
			return ops.Result{Message: kind + " aplicado pero el estado no se pudo guardar"}, err
		}
		return ops.Result{Message: kind + " completado: " + image}, nil
	}

	// Falla: restaurar la imagen previa (contexto desacoplado: el actual puede haber expirado).
	rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), time.Duration(d.Env.Health.TimeoutSeconds)*time.Second+60*time.Second)
	defer rcancel()
	res := ops.Result{RolledBackTo: old.Image}
	if err := r.Compose.WriteOverride(d.Env.Project, varsOf(d, cur)); err != nil {
		res.Message = kind + " falló y no se pudo restaurar el override"
		return res, errors.Join(upErr, err)
	}
	if err := r.Compose.Up(rctx, d); err != nil {
		res.Message = kind + " falló y la restauración también falló"
		return res, errors.Join(upErr, err)
	}
	if old.Image == "" {
		res.Message = kind + " falló; restaurada la configuración por defecto"
	} else {
		res.Message = kind + " falló; restaurada la imagen previa"
	}
	return res, upErr
}
