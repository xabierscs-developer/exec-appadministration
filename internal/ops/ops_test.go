package ops

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func wait(t *testing.T, m *Manager, id string) Operation {
	t.Helper()
	for i := 0; i < 500; i++ {
		o, _ := m.Get(id)
		if o.State == "succeeded" || o.State == "failed" {
			return o
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timeout esperando operación")
	return Operation{}
}

func TestIdempotency(t *testing.T) {
	m := NewManager(4, time.Hour)
	defer m.Close()
	var runs atomic.Int32
	fn := func(context.Context) (Result, error) { runs.Add(1); return Result{Message: "ok"}, nil }
	a, created, err := m.Submit("a:pro", "req-1", "start", "a:pro", time.Second, fn)
	if err != nil || !created {
		t.Fatal(err, created)
	}
	b, created, err := m.Submit("a:pro", "req-1", "start", "a:pro", time.Second, fn)
	if err != nil || created || b.ID != a.ID {
		t.Fatalf("repetición: %+v %v %v", b, created, err)
	}
	if _, _, err := m.Submit("a:pro", "req-1", "stop", "a:pro", time.Second, fn); !errors.Is(err, ErrConflict) {
		t.Fatalf("esperaba conflicto, got %v", err)
	}
	// mismo requestId en otro scope es independiente
	if c, created, _ := m.Submit("b:pro", "req-1", "start", "b:pro", time.Second, fn); !created || c.ID == a.ID {
		t.Fatal("scope debería aislar")
	}
	if o := wait(t, m, a.ID); o.State != "succeeded" || o.Message != "ok" || o.StartedAt == nil || o.FinishedAt == nil {
		t.Fatalf("%+v", o)
	}
}

func TestSerializedPerLock(t *testing.T) {
	m := NewManager(8, time.Hour)
	defer m.Close()
	var cur, max atomic.Int32
	fn := func(context.Context) (Result, error) {
		n := cur.Add(1)
		for {
			o := max.Load()
			if n <= o || max.CompareAndSwap(o, n) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		cur.Add(-1)
		return Result{}, nil
	}
	var ids []string
	for i := 0; i < 5; i++ {
		o, _, _ := m.Submit("a:pro", string(rune('a'+i))+"-req", "x", "a:pro", time.Second, fn)
		ids = append(ids, o.ID)
	}
	for _, id := range ids {
		wait(t, m, id)
	}
	if max.Load() != 1 {
		t.Fatalf("concurrencia máxima por despliegue = %d", max.Load())
	}
}

func TestFailureAndTimeout(t *testing.T) {
	m := NewManager(2, time.Hour)
	defer m.Close()
	o, _, _ := m.Submit("s", "r1", "f", "k1", time.Second, func(context.Context) (Result, error) {
		return Result{RolledBackTo: "img"}, errors.New("boom")
	})
	if r := wait(t, m, o.ID); r.State != "failed" || r.RolledBackTo != "img" {
		t.Fatalf("%+v", r)
	}
	o, _, _ = m.Submit("s", "r2", "f", "k2", 20*time.Millisecond, func(ctx context.Context) (Result, error) {
		<-ctx.Done()
		return Result{}, ctx.Err()
	})
	if r := wait(t, m, o.ID); r.State != "failed" {
		t.Fatalf("%+v", r)
	}
	o, _, _ = m.Submit("s", "r3", "f", "k3", time.Second, func(context.Context) (Result, error) { panic("x") })
	if r := wait(t, m, o.ID); r.State != "failed" {
		t.Fatalf("%+v", r)
	}
}

func TestMaxConcurrent(t *testing.T) {
	m := NewManager(2, time.Hour)
	defer m.Close()
	var cur, max atomic.Int32
	var mu sync.Mutex
	fn := func(context.Context) (Result, error) {
		n := cur.Add(1)
		mu.Lock()
		if n > max.Load() {
			max.Store(n)
		}
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		cur.Add(-1)
		return Result{}, nil
	}
	var ids []string
	for i := 0; i < 6; i++ {
		k := string(rune('a' + i))
		o, _, _ := m.Submit(k, "req", "x", k, time.Second, fn)
		ids = append(ids, o.ID)
	}
	for _, id := range ids {
		wait(t, m, id)
	}
	if max.Load() > 2 {
		t.Fatalf("max=%d", max.Load())
	}
}

func TestSignalDir(t *testing.T) {
	dir := t.TempDir()
	h := SignalDir{Dir: dir}
	if err := h.Trigger(context.Background(), "rm -rf /", "req-1"); err == nil {
		t.Fatal("op no permitida")
	}
	if err := h.Trigger(context.Background(), "reboot", "bad id;"); err == nil {
		t.Fatal("requestId inválido")
	}
	if err := h.Trigger(context.Background(), "reboot", "req-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "reboot")); err != nil {
		t.Fatal(err)
	}
	if err := h.Trigger(context.Background(), "reboot", "req-2"); err == nil {
		t.Fatal("pendiente: esperaba error")
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 1 {
		t.Fatalf("restos temporales: %v", ents)
	}
}
