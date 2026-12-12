// Package state persiste la imagen actual y previa por componente (escritura atómica).
package state

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sync"
)

type Component struct {
	Image          string `json:"image"`
	Digest         string `json:"digest"`
	Previous       string `json:"previous,omitempty"`
	PreviousDigest string `json:"previousDigest,omitempty"`
	UpdatedAt      string `json:"updatedAt"`
}

type fileData struct {
	Version     int                             `json:"version"`
	Deployments map[string]map[string]Component `json:"deployments"` // "app:env" -> repo -> componente
}

type Store struct {
	mu   sync.Mutex
	path string
	data fileData
}

func Open(path string) (*Store, error) {
	s := &Store{path: path, data: fileData{Version: 1, Deployments: map[string]map[string]Component{}}}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.data); err != nil {
		return nil, err
	}
	if s.data.Deployments == nil {
		s.data.Deployments = map[string]map[string]Component{}
	}
	return s, nil
}

// Get devuelve una copia de los componentes del despliegue (repo -> componente).
func (s *Store) Get(deployment string) map[string]Component {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]Component{}
	for k, v := range s.data.Deployments[deployment] {
		out[k] = v
	}
	return out
}

func (s *Store) Set(deployment, repo string, c Component) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.data.Deployments[deployment]
	if m == nil {
		m = map[string]Component{}
		s.data.Deployments[deployment] = m
	}
	old, had := m[repo]
	m[repo] = c
	if err := s.flush(); err != nil {
		if had {
			m[repo] = old
		} else {
			delete(m, repo)
		}
		return err
	}
	return nil
}

func (s *Store) flush() error {
	b, err := json.MarshalIndent(s.data, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, b, 0o640)
}

// WriteFileAtomic escribe en un temporal del mismo directorio, fsync y rename.
func WriteFileAtomic(path string, b []byte, perm os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err = os.Chmod(tmp, perm); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
