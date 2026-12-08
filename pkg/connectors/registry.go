package connectors

import (
	"slices"
	"sync"
)

// Registry manages registered backend connector providers.
type Registry struct {
	mu        sync.RWMutex
	providers map[Kind]Provider
}

// NewRegistry creates a provider registry populated with the given providers.
func NewRegistry(providers ...Provider) (*Registry, error) {
	r := &Registry{providers: make(map[Kind]Provider, len(providers))}
	for _, p := range providers {
		if err := r.Register(p); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// DefaultRegistry returns a registry pre-populated with all built-in providers.
func DefaultRegistry() *Registry {
	r, err := NewRegistry(
		postgresProvider{},
		mysqlProvider{},
		redisProvider{},
		jenkinsProvider{},
		kubernetesProvider{},
	)
	if err != nil {
		panic(err)
	}
	return r
}

// Register adds a new pluggable provider to the registry.
func (r *Registry) Register(p Provider) error {
	if r == nil || p == nil || !ValidKind(p.Kind()) {
		return ErrInput
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.providers[p.Kind()]; exists {
		return ErrInput
	}
	r.providers[p.Kind()] = p
	return nil
}

// Get looks up a provider by its Kind.
func (r *Registry) Get(kind Kind) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[kind]
	return p, ok
}

// All returns all registered providers sorted deterministically by Kind.
func (r *Registry) All() []Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	kinds := make([]Kind, 0, len(r.providers))
	for k := range r.providers {
		kinds = append(kinds, k)
	}
	slices.Sort(kinds)
	out := make([]Provider, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, r.providers[k])
	}
	return out
}

// Descriptors returns the public descriptors of all registered providers.
func (r *Registry) Descriptors() []ProviderDescriptor {
	all := r.All()
	out := make([]ProviderDescriptor, 0, len(all))
	for _, p := range all {
		out = append(out, p.Descriptor())
	}
	return out
}
