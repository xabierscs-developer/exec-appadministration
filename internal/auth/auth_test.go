package auth

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestMiddleware(t *testing.T) {
	a, err := New("0123456789abcdef-secret\n")
	if err != nil {
		t.Fatal(err)
	}
	h := a.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	cases := map[string]int{
		"":                               401,
		"Bearer ":                        401,
		"Bearer wrong":                   401,
		"Basic 0123456789abcdef-secret":  401,
		"Bearer 0123456789abcdef-secret": 204,
		"bearer 0123456789abcdef-secret": 204,
	}
	for hdr, want := range cases {
		req := httptest.NewRequest("GET", "/", nil)
		if hdr != "" {
			req.Header.Set("Authorization", hdr)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("%q: got %d want %d", hdr, rec.Code, want)
		}
	}
}

func TestShortTokenRejected(t *testing.T) {
	if _, err := New("short"); err == nil {
		t.Fatal("esperaba error")
	}
	p := filepath.Join(t.TempDir(), "tok")
	_ = os.WriteFile(p, []byte("0123456789abcdefgh"), 0o600)
	if _, err := FromFile(p); err != nil {
		t.Fatal(err)
	}
	if _, err := FromFile(p + "x"); err == nil {
		t.Fatal("esperaba error")
	}
}
