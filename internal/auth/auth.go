// Package auth implementa la autenticación Bearer con comparación en tiempo constante.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net/http"
	"os"
	"strings"
)

const MinTokenLen = 16

type Authenticator struct {
	sum [sha256.Size]byte
}

func New(token string) (*Authenticator, error) {
	token = strings.TrimSpace(token)
	if len(token) < MinTokenLen {
		return nil, errors.New("el token debe tener al menos 16 caracteres")
	}
	return &Authenticator{sum: sha256.Sum256([]byte(token))}, nil
}

// FromFile lee el token de un fichero (p. ej. un Docker secret).
func FromFile(path string) (*Authenticator, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return New(string(b))
}

// Check compara hashes SHA-256 con ConstantTimeCompare: no filtra ni el contenido ni la longitud.
func (a *Authenticator) Check(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	const p = "Bearer "
	if len(h) <= len(p) || !strings.EqualFold(h[:len(p)], p) {
		return false
	}
	got := sha256.Sum256([]byte(strings.TrimSpace(h[len(p):])))
	return subtle.ConstantTimeCompare(got[:], a.sum[:]) == 1
}

func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !a.Check(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="executor"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		next.ServeHTTP(w, r)
	})
}
