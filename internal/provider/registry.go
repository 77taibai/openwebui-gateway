package provider

import (
	"fmt"
	"sort"
	"sync"
)

// Registry maps source names to their factories.
type Registry struct {
	mu        sync.RWMutex
	factories map[string]Factory
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{factories: make(map[string]Factory)}
}

// Register adds a factory under name. Registering the same name twice is a
// programming error and is reported instead of silently overwriting.
func (r *Registry) Register(name string, f Factory) error {
	if name == "" {
		return fmt.Errorf("provider: cannot register a source with an empty name")
	}
	if f == nil {
		return fmt.Errorf("provider: cannot register nil factory for %q", name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.factories[name]; exists {
		return fmt.Errorf("provider: source %q is already registered", name)
	}
	r.factories[name] = f
	return nil
}

// Names lists the registered sources in alphabetical order.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.factories))
	for name := range r.factories {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Build constructs the named source with the given environment namespace.
func (r *Registry) Build(name string, env Env) (Provider, error) {
	r.mu.RLock()
	f, ok := r.factories[name]
	r.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("provider: unknown source %q (available: %v)", name, r.Names())
	}
	p, err := f(env)
	if err != nil {
		return nil, fmt.Errorf("provider: cannot build source %q: %w", name, err)
	}
	if p == nil {
		return nil, fmt.Errorf("provider: factory for %q returned no provider", name)
	}
	return p, nil
}
