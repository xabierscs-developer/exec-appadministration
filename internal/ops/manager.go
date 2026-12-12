// Package ops contiene la cola de operaciones (idempotente por requestId, una mutante por
// despliegue) y el puerto HostOps para operaciones del host.
package ops

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sync"
	"time"
)

type Result struct {
	Message      string
	RolledBackTo string
}

type Func func(ctx context.Context) (Result, error)

type Operation struct {
	ID           string     `json:"operationId"`
	State        string     `json:"state"` // pending|running|succeeded|failed
	Message      string     `json:"message"`
	RolledBackTo string     `json:"rolledBackTo,omitempty"`
	StartedAt    *time.Time `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt"`

	scope, requestID, fingerprint string
}

var ErrConflict = errors.New("requestId ya usado con una operación distinta")

type Manager struct {
	mu        sync.Mutex
	ops       map[string]*Operation
	byKey     map[string]string
	locks     map[string]chan struct{}
	sem       chan struct{}
	ctx       context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	retention time.Duration
	Log       func(op Operation, scope string)
}

func NewManager(maxConcurrent int, retention time.Duration) *Manager {
	if maxConcurrent < 1 {
		maxConcurrent = 1
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Manager{ops: map[string]*Operation{}, byKey: map[string]string{}, locks: map[string]chan struct{}{},
		sem: make(chan struct{}, maxConcurrent), ctx: ctx, cancel: cancel, retention: retention}
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Submit encola fn. scope aísla requestIds (p. ej. "app:env" o "host"); lockKey serializa
// operaciones mutantes; fingerprint describe la operación para detectar reutilización de requestId.
// created=false indica repetición idempotente (devuelve la operación original).
func (m *Manager) Submit(scope, requestID, fingerprint, lockKey string, timeout time.Duration, fn Func) (op Operation, created bool, err error) {
	m.mu.Lock()
	m.prune()
	key := scope + "|" + requestID
	if id, ok := m.byKey[key]; ok {
		o := m.ops[id]
		if o.fingerprint != fingerprint {
			m.mu.Unlock()
			return Operation{}, false, ErrConflict
		}
		c := *o
		m.mu.Unlock()
		return c, false, nil
	}
	o := &Operation{ID: newID(), State: "pending", scope: scope, requestID: requestID, fingerprint: fingerprint}
	m.ops[o.ID] = o
	m.byKey[key] = o.ID
	lock := m.locks[lockKey]
	if lock == nil {
		lock = make(chan struct{}, 1)
		m.locks[lockKey] = lock
	}
	c := *o
	m.mu.Unlock()

	m.wg.Add(1)
	go m.run(o, lock, timeout, fn)
	return c, true, nil
}

func (m *Manager) run(o *Operation, lock chan struct{}, timeout time.Duration, fn Func) {
	defer m.wg.Done()
	select {
	case lock <- struct{}{}:
	case <-m.ctx.Done():
		m.finish(o, Result{}, m.ctx.Err())
		return
	}
	defer func() { <-lock }()
	select {
	case m.sem <- struct{}{}:
	case <-m.ctx.Done():
		m.finish(o, Result{}, m.ctx.Err())
		return
	}
	defer func() { <-m.sem }()

	m.mu.Lock()
	now := time.Now().UTC()
	o.State, o.StartedAt = "running", &now
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(m.ctx, timeout)
	defer cancel()
	var res Result
	var err error
	func() {
		defer func() {
			if r := recover(); r != nil {
				err = errors.New("pánico interno en la operación")
			}
		}()
		res, err = fn(ctx)
	}()
	m.finish(o, res, err)
}

func (m *Manager) finish(o *Operation, res Result, err error) {
	m.mu.Lock()
	now := time.Now().UTC()
	o.FinishedAt = &now
	o.RolledBackTo = res.RolledBackTo
	if err != nil {
		o.State = "failed"
		o.Message = err.Error()
		if res.Message != "" {
			o.Message = res.Message + ": " + err.Error()
		}
	} else {
		o.State, o.Message = "succeeded", res.Message
	}
	c := *o
	logf := m.Log
	m.mu.Unlock()
	if logf != nil {
		logf(c, o.scope)
	}
}

func (m *Manager) Get(id string) (Operation, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	o, ok := m.ops[id]
	if !ok {
		return Operation{}, false
	}
	return *o, true
}

// prune elimina operaciones terminadas más antiguas que la retención (mu tomado).
func (m *Manager) prune() {
	if m.retention <= 0 {
		return
	}
	for id, o := range m.ops {
		if o.FinishedAt != nil && time.Since(*o.FinishedAt) > m.retention {
			delete(m.ops, id)
			delete(m.byKey, o.scope+"|"+o.requestID)
		}
	}
}

// Close cancela las operaciones en curso y espera a que terminen.
func (m *Manager) Close() { m.cancel(); m.wg.Wait() }
