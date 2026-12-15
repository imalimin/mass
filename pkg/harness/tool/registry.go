// Package tool provides pluggable tool registration, JSON Schema argument
// validation, capability-based routing, and ToolOutcome persistence.
package tool

import (
	"fmt"
	"sort"
	"sync"

	"github.com/imalimin/mass/pkg/harness/core"
)

// Registry manages registered ToolHandlers and resolves enabled subsets.
type Registry struct {
	mu       sync.RWMutex
	handlers map[string]core.ToolHandler
	order    []string
}

// NewRegistry creates an empty pluggable Registry.
func NewRegistry(handlers ...core.ToolHandler) *Registry {
	r := &Registry{
		handlers: make(map[string]core.ToolHandler, len(handlers)),
	}
	for _, h := range handlers {
		if h != nil {
			r.Register(h)
		}
	}
	return r
}

// Register adds or replaces a ToolHandler by its Spec().Name.
func (r *Registry) Register(h core.ToolHandler) {
	if h == nil {
		return
	}
	name := h.Spec().Name
	if name == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.handlers[name]; !exists {
		r.order = append(r.order, name)
	}
	r.handlers[name] = h
}

// Get looks up a handler by name.
func (r *Registry) Get(name string) (core.ToolHandler, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	h, ok := r.handlers[name]
	return h, ok
}

// Specs returns all registered ToolSpecs in registration order.
func (r *Registry) Specs() []core.ToolSpec {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]core.ToolSpec, 0, len(r.order))
	for _, name := range r.order {
		if h, ok := r.handlers[name]; ok {
			out = append(out, h.Spec())
		}
	}
	return out
}

// Resolve returns ToolSpecs for the requested tool names. When names is empty,
// all registered tools are returned.
func (r *Registry) Resolve(names []string) ([]core.ToolSpec, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if len(names) == 0 {
		out := make([]core.ToolSpec, 0, len(r.order))
		for _, name := range r.order {
			out = append(out, r.handlers[name].Spec())
		}
		return out, nil
	}
	seen := make(map[string]bool, len(names))
	out := make([]core.ToolSpec, 0, len(names))
	for _, name := range names {
		if seen[name] {
			return nil, fmt.Errorf("%w: duplicate tool %q", core.ErrTool, name)
		}
		seen[name] = true
		h, ok := r.handlers[name]
		if !ok {
			return nil, fmt.Errorf("%w: unknown tool %q", core.ErrTool, name)
		}
		out = append(out, h.Spec())
	}
	return out, nil
}

// Clone returns a shallow copy of the Registry containing only the specified tool names.
func (r *Registry) Clone(allowedNames []string) *Registry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	next := NewRegistry()
	if len(allowedNames) == 0 {
		for _, name := range r.order {
			next.Register(r.handlers[name])
		}
		return next
	}
	for _, name := range allowedNames {
		if h, ok := r.handlers[name]; ok {
			next.Register(h)
		}
	}
	return next
}

// Names returns sorted registered tool names.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := append([]string(nil), r.order...)
	sort.Strings(out)
	return out
}
