package state

import (
	"path/filepath"
	"testing"
)

func TestPersist(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "state.json")
	s, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("a:pro", "ghcr.io/x/y", Component{Image: "i1", Previous: "i0"}); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(p)
	if err != nil {
		t.Fatal(err)
	}
	c := s2.Get("a:pro")["ghcr.io/x/y"]
	if c.Image != "i1" || c.Previous != "i0" {
		t.Fatalf("got %+v", c)
	}
	if len(s2.Get("nope")) != 0 {
		t.Fatal("esperaba vacío")
	}
}
