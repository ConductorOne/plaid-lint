// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package analyzers

import (
	"fmt"
	"sync"

	"golang.org/x/tools/go/analysis"
)

// Registry holds the set of AnalyzerDescriptors plaid-lint knows
// about. Tests construct a Registry directly; the production binary
// uses the package-level default (BundledRegistry) populated by the
// init() in bundled.go.
type Registry struct {
	mu     sync.RWMutex
	parent *Registry
	byPtr  map[*analysis.Analyzer]*AnalyzerDescriptor
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{byPtr: make(map[*analysis.Analyzer]*AnalyzerDescriptor)}
}

// NewOverlay returns a Registry whose Lookup falls back to parent when
// an analyzer is not registered directly in the overlay. Register calls
// on the overlay never mutate parent.
func NewOverlay(parent *Registry) *Registry {
	return &Registry{
		parent: parent,
		byPtr:  make(map[*analysis.Analyzer]*AnalyzerDescriptor),
	}
}

// Register adds d to the registry, keyed on d.Analyzer. Replaces any
// previous descriptor for the same analyzer pointer. Panics if
// d.Analyzer is nil or d.ConfigSalt is nil — those are required
// schema fields.
//
// If d.AnalyzerVersion is empty, the registry fills it with the
// process binary version (see ProcessBinaryVersion). All bundled
// analyzers share the same binary version because they all live in
// the plaid-lint executable.
func (r *Registry) Register(d *AnalyzerDescriptor) {
	if d == nil {
		panic("analyzers: Register(nil)")
	}
	if d.Analyzer == nil {
		panic("analyzers: Register: descriptor has nil Analyzer")
	}
	if d.ConfigSalt == nil {
		panic(fmt.Sprintf("analyzers: Register %q: descriptor has nil ConfigSalt", d.Analyzer.Name))
	}
	if d.AnalyzerVersion == "" {
		d.AnalyzerVersion = ProcessBinaryVersion()
	}
	r.mu.Lock()
	r.byPtr[d.Analyzer] = d
	r.mu.Unlock()
}

// Lookup returns the descriptor for a, or nil if a is not registered.
func (r *Registry) Lookup(a *analysis.Analyzer) *AnalyzerDescriptor {
	if r == nil || a == nil {
		return nil
	}
	r.mu.RLock()
	d := r.byPtr[a]
	parent := r.parent
	r.mu.RUnlock()
	if d != nil {
		return d
	}
	return parent.Lookup(a)
}

// All returns a snapshot of all registered descriptors. The slice
// order is unspecified.
func (r *Registry) All() []*AnalyzerDescriptor {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	parent := r.parent
	local := make(map[*analysis.Analyzer]*AnalyzerDescriptor, len(r.byPtr))
	for k, v := range r.byPtr {
		local[k] = v
	}
	r.mu.RUnlock()

	if parent == nil {
		out := make([]*AnalyzerDescriptor, 0, len(local))
		for _, d := range local {
			out = append(out, d)
		}
		return out
	}

	parentAll := parent.All()
	out := make([]*AnalyzerDescriptor, 0, len(parentAll)+len(local))
	for _, d := range parentAll {
		if _, overridden := local[d.Analyzer]; !overridden {
			out = append(out, d)
		}
	}
	for _, d := range local {
		out = append(out, d)
	}
	return out
}

// BundledRegistry is the process-global registry populated at init
// time by the bundled descriptors. Production callers (the gopls
// fork's analysis driver) consult this registry; tests can pass a
// custom Registry through the L1 wiring.
var BundledRegistry = NewRegistry()
