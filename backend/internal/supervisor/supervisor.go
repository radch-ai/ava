// Package supervisor keeps ava-owned units running while ava runs and
// restarts a unit that fails. Any command-based feature joins it by
// implementing suture.Service; spawning and stopping stay with the feature.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"github.com/thejerf/suture/v4"
)

const (
	DefaultStopTimeout = 20 * time.Second // root, and units that override nothing
	FailureThreshold   = 3
	FailureDecay       = 60.0 // seconds
	FailureBackoff     = 30 * time.Second
)

// StopTimeout is implemented by units that unwind longer than DefaultStopTimeout.
type StopTimeout interface{ StopTimeout() time.Duration }

type Manager struct {
	ctx     context.Context // cancelled by Close; Ensure is a no-op afterwards
	root    *suture.Supervisor
	log     zerolog.Logger
	cancel  context.CancelFunc
	stopped chan struct{} // closed once root.Serve returned
	mu      sync.Mutex
	units   map[string]*unit
}

type unit struct {
	token   suture.ServiceToken // the unit supervisor's slot in the root
	adapter *adapter            // the owner currently registered under the key
}

var errNilWhileAlive = errors.New("service returned nil while its unit was still running")

func New(name string, log zerolog.Logger) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{ctx: ctx, log: log, cancel: cancel, stopped: make(chan struct{}), units: map[string]*unit{}}
	m.root = suture.New(name, suture.Spec{Timeout: DefaultStopTimeout, EventHook: m.hook})
	served := m.root.ServeBackground(ctx)
	go func() {
		// ServeBackground sends the root's return value once. Receiving it
		// lets this goroutine close stopped, which Close awaits.
		for range served {
			break
		}
		close(m.stopped)
	}()
	return m
}

// Ensure starts svc under key. Re-registering the same service instance
// while its unit runs is a no-op; a different service instance replaces
// the registered unit, so a re-arm that lands while the old unit is still
// retiring is not lost. Each unit gets its own supervisor so backoff
// stays local.
func (m *Manager) Ensure(key string, svc suture.Service) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return
	}
	old, running := m.units[key]
	if running && sameService(old.adapter.svc, svc) {
		return
	}
	timeout := DefaultStopTimeout
	if t, ok := svc.(StopTimeout); ok && t.StopTimeout() > 0 {
		timeout = t.StopTimeout()
	}
	unitSup := suture.New(key, suture.Spec{
		FailureThreshold: FailureThreshold, FailureDecay: FailureDecay, FailureBackoff: FailureBackoff,
		Timeout: timeout, EventHook: m.hook,
	})
	a := &adapter{m: m, key: key, svc: svc}
	unitSup.Add(a) // queued: it starts when the unit supervisor's Serve begins
	m.units[key] = &unit{token: m.root.Add(unitSup), adapter: a}
	if running {
		// The replaced unit winds down asynchronously; its retire sees a
		// different owner under the key and stays quiet.
		_ = m.root.Remove(old.token)
	}
}

// sameService reports whether two service values are the same instance.
// Pointer-backed services (every unit in ava) compare by address; a
// value of a non-comparable type (a func, say) has no instance identity
// and is treated as a new registration.
func sameService(a, b suture.Service) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	ta, tb := reflect.TypeOf(a), reflect.TypeOf(b)
	if ta != tb || !ta.Comparable() {
		return false
	}
	return a == b
}

// Remove stops and forgets the unit under key without waiting. Safe to call
// under a mutex Serve takes.
func (m *Manager) Remove(key string) {
	u, ok := m.take(key)
	if !ok {
		return
	}
	_ = m.root.Remove(u.token)
}

// Stop stops the unit under key and waits up to wait for its supervisor
// to return — including a unit sitting in backoff, which returns at once.
// It returns an error wrapping suture.ErrTimeout when the wait expires.
func (m *Manager) Stop(key string, wait time.Duration) error {
	u, ok := m.take(key)
	if !ok {
		return nil
	}
	err := m.root.RemoveAndWait(u.token, wait)
	switch {
	case err == nil, errors.Is(err, suture.ErrSupervisorNotRunning):
		return nil
	case errors.Is(err, suture.ErrTimeout):
		return fmt.Errorf("stop %q: %w", key, suture.ErrTimeout)
	default:
		return fmt.Errorf("stop %q: %w", key, err)
	}
}

// Close stops every unit and the root. It is idempotent. It returns an error
// wrapping ctx.Err() when the root has not finished by the deadline.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	clear(m.units)
	m.cancel()
	m.mu.Unlock()
	select {
	case <-m.stopped:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("supervisor close: %w", ctx.Err())
	}
}

// take removes and returns the unit under key.
func (m *Manager) take(key string) (u *unit, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	u, ok = m.units[key]
	if ok {
		delete(m.units, key)
	}
	return u, ok
}

// retire forgets the unit owned by a after it stopped itself. A key
// already gone, a deliberate Stop/Remove/Close, or a replacement Ensure
// that installed a different owner leaves the map alone: stay quiet.
func (m *Manager) retire(a *adapter) {
	m.mu.Lock()
	u, ok := m.units[a.key]
	if !ok || u.adapter != a {
		m.mu.Unlock()
		return
	}
	delete(m.units, a.key)
	m.mu.Unlock()
	m.log.Info().Str("unit", a.key).Msg("supervisor: unit stopped permanently")
	_ = m.root.Remove(u.token)
}

func (m *Manager) hook(e suture.Event) {
	switch ev := e.(type) {
	case suture.EventServiceTerminate:
		event := m.log.Warn().Str("unit", ev.SupervisorName).
			Float64("failures", ev.CurrentFailures).Bool("restarting", ev.Restarting)
		if err, ok := ev.Err.(error); ok && err != nil {
			event = event.Err(err)
		}
		event.Msg("supervisor: unit failed")
	case suture.EventServicePanic:
		m.log.Error().Str("unit", ev.SupervisorName).Str("panic", ev.PanicMsg).Msg("supervisor: unit panicked")
	case suture.EventStopTimeout:
		m.log.Warn().Str("unit", ev.SupervisorName).Msg("supervisor: unit did not stop in time")
	case suture.EventBackoff:
		m.log.Warn().Str("unit", ev.SupervisorName).Msg("supervisor: unit backing off")
	case suture.EventResume:
		m.log.Info().Str("unit", ev.SupervisorName).Msg("supervisor: unit resuming")
	}
}

type adapter struct {
	m   *Manager
	key string
	svc suture.Service
}

func (a *adapter) String() string { return a.key }

// Serve adapts the unit's rules. suture calls it again after a plain
// failure, so nothing here may assume a single run.
func (a *adapter) Serve(ctx context.Context) error {
	err := a.svc.Serve(ctx)
	switch {
	case errors.Is(err, suture.ErrDoNotRestart):
		a.m.retire(a)
		return suture.ErrDoNotRestart
	case err == nil && ctx.Err() != nil:
		a.m.retire(a)
		return suture.ErrDoNotRestart
	case err == nil:
		return errNilWhileAlive
	}
	return err
}
