package discovery

import (
	"context"
	"errors"
	"sync"

	"github.com/karlrissland/homelab-api2mcp/internal/manifest"
)

// ErrRegistrationUnavailable means a generation is withdrawn or not ready.
var ErrRegistrationUnavailable = errors.New("registration generation unavailable")

// Admissions fences installed registrations independently of informer delivery.
// It supports one active gateway; cancellation only bounds local gateway work.
type Admissions struct {
	mu      sync.Mutex
	routes  map[string]*admission
	retired map[string]map[string]*admission
}

type admission struct {
	generation string
	withdrawn  bool
	next       uint64
	calls      map[uint64]context.CancelFunc
	idle       chan struct{}
}

// NewAdmissions creates a process-local admission index.
func NewAdmissions() *Admissions {
	return &Admissions{routes: make(map[string]*admission), retired: make(map[string]map[string]*admission)}
}

func newAdmission(generation string) *admission {
	idle := make(chan struct{})
	close(idle)
	return &admission{generation: generation, calls: make(map[uint64]context.CancelFunc), idle: idle}
}

// Observe sets the desired generation, cancelling superseded local requests.
func (a *Admissions) Observe(name, generation string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if old := a.routes[name]; old != nil {
		if old.generation == generation {
			return
		}
		old.withdrawn = true
		for _, cancel := range old.calls {
			cancel()
		}
		if len(old.calls) != 0 {
			if a.retired[name] == nil {
				a.retired[name] = make(map[string]*admission)
			}
			a.retired[name][old.generation] = old
		}
	}
	a.routes[name] = newAdmission(generation)
}

// Begin atomically admits a request to an exact ready generation.
func (a *Admissions) Begin(ctx context.Context, app manifest.App, ready bool) (context.Context, func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.routes[app.Name]
	if app.Registration == nil {
		if current != nil {
			return ctx, nil, ErrRegistrationUnavailable
		}
		return ctx, func() {}, nil
	}
	generation := app.Registration.Generation
	if !ready || generation == "" {
		return ctx, nil, ErrRegistrationUnavailable
	}
	if current == nil {
		current = newAdmission(generation)
		a.routes[app.Name] = current
	}
	if current.withdrawn || current.generation != generation {
		return ctx, nil, ErrRegistrationUnavailable
	}
	if len(current.calls) == 0 {
		current.idle = make(chan struct{})
	}
	current.next++
	id := current.next
	callCtx, cancel := context.WithCancel(ctx)
	current.calls[id] = cancel
	var once sync.Once
	return callCtx, func() {
		once.Do(func() {
			cancel()
			a.mu.Lock()
			defer a.mu.Unlock()
			delete(current.calls, id)
			if len(current.calls) == 0 {
				close(current.idle)
				if a.retired[app.Name][generation] == current {
					delete(a.retired[app.Name], generation)
					if len(a.retired[app.Name]) == 0 {
						delete(a.retired, app.Name)
					}
				}
			}
		})
	}, nil
}

// Available reports observed admission state without admitting a request.
func (a *Admissions) Available(name, generation string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.routes[name]
	return current != nil && !current.withdrawn && current.generation == generation
}

// State observes local completion without changing admission or cancelling work.
// An empty generation observes every locally tracked generation for the route.
func (a *Admissions) State(name, generation string) (withdrawn bool, inFlight int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	current := a.routes[name]
	if current == nil {
		return true, 0
	}
	if generation != "" && current.generation != generation {
		if old := a.retired[name][generation]; old != nil {
			return old.withdrawn && len(old.calls) == 0, len(old.calls)
		}
		return false, 0
	}
	inFlight = len(current.calls)
	if generation == "" {
		for _, old := range a.retired[name] {
			inFlight += len(old.calls)
		}
	}
	return current.withdrawn && inFlight == 0, inFlight
}

// Withdraw prevents admissions and cancels/drains the exact local generation.
// A timed-out withdrawal remains fenced and must never be reported as success.
func (a *Admissions) Withdraw(ctx context.Context, name, generation string) error {
	a.mu.Lock()
	current := a.routes[name]
	if current == nil {
		current = newAdmission(generation)
		a.routes[name] = current
	}
	if current.generation != generation {
		a.mu.Unlock()
		return ErrRegistrationUnavailable
	}
	current.withdrawn = true
	for _, cancel := range current.calls {
		cancel()
	}
	idle := current.idle
	a.mu.Unlock()
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ApplyConfigMap publishes an already persisted registration without informer lag.
// The caller must pass the object returned by the API server, never a draft.
func (t *Table) ApplyConfigMap(app manifest.App) {
	t.mu.Lock()
	defer t.mu.Unlock()
	source := app.Namespace + "/" + app.Registration.ConfigMapName
	t.routes[app.Name] = cloneApp(&app)
	t.sourceToApp[source] = app.Name
	t.appToSource[app.Name] = source
}

// WithdrawSource removes a registration from local discovery immediately.
func (t *Table) WithdrawSource(namespace, configMapName string) {
	t.removeBySource(namespace + "/" + configMapName)
}
