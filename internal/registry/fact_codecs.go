// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package registry

import (
	"reflect"
	"slices"

	contextcheckpass "github.com/kkHAIKE/contextcheck"
	"golang.org/x/tools/go/analysis"

	"github.com/conductorone/plaid-lint/internal/gopls/facts"
)

// Upstream fact types whose gob encoding is nondeterministic because
// they hold maps (gob iterates maps in random order). The type is
// unexported upstream, so the codec below reaches its fields by
// reflection and swaps them for sorted-slice wire values when a fact
// set is serialized. TestFactCodecs_* pins the upstream field set so
// a dependency bump that adds a field fails loudly instead of
// silently dropping it on the wire.
//
//   - contextcheck: *ctxFact (map[string]resInfo{Valid bool; Funcs
//     []string; ReqCtx bool; Skip bool; EntryType entryType})
var (
	contextcheckFact     = contextcheckpass.NewAnalyzer(contextcheckpass.Configuration{}).FactTypes[0]
	contextcheckFactType = reflect.TypeOf(contextcheckFact)
)

func init() {
	facts.RegisterWireCodec(contextcheckFact, (*contextcheckFactWire)(nil), facts.WireCodec{
		ToWire:   contextcheckToWire,
		FromWire: contextcheckFromWire,
	})
}

// contextcheckFactWire is the serialized form of contextcheck's
// ctxFact map, as entries sorted by key.
type contextcheckFactWire struct {
	Entries []contextcheckEntry
}

type contextcheckEntry struct {
	Key       string
	Valid     bool
	Funcs     []string
	ReqCtx    bool
	Skip      bool
	EntryType int64
}

func (*contextcheckFactWire) AFact() {}

func contextcheckToWire(f analysis.Fact) analysis.Fact {
	m := reflect.ValueOf(f).Elem()
	w := &contextcheckFactWire{}
	for _, k := range sortedMapKeys(m) {
		v := m.MapIndex(k)
		w.Entries = append(w.Entries, contextcheckEntry{
			Key:       k.String(),
			Valid:     v.FieldByName("Valid").Bool(),
			Funcs:     v.FieldByName("Funcs").Interface().([]string),
			ReqCtx:    v.FieldByName("ReqCtx").Bool(),
			Skip:      v.FieldByName("Skip").Bool(),
			EntryType: v.FieldByName("EntryType").Int(),
		})
	}
	return w
}

func contextcheckFromWire(f analysis.Fact) analysis.Fact {
	w := f.(*contextcheckFactWire)
	fact := reflect.New(contextcheckFactType.Elem())
	if len(w.Entries) > 0 {
		mp := makeMap(fact.Elem())
		vt := mp.Type().Elem()
		for _, e := range w.Entries {
			v := reflect.New(vt).Elem()
			v.FieldByName("Valid").SetBool(e.Valid)
			v.FieldByName("Funcs").Set(reflect.ValueOf(e.Funcs))
			v.FieldByName("ReqCtx").SetBool(e.ReqCtx)
			v.FieldByName("Skip").SetBool(e.Skip)
			v.FieldByName("EntryType").SetInt(e.EntryType)
			mp.SetMapIndex(reflect.ValueOf(e.Key), v)
		}
	}
	return fact.Interface().(analysis.Fact)
}

// sortedMapKeys returns the keys of a string-kinded map in sorted order.
func sortedMapKeys(m reflect.Value) []reflect.Value {
	keys := m.MapKeys()
	slices.SortFunc(keys, func(a, b reflect.Value) int {
		switch x, y := a.String(), b.String(); {
		case x < y:
			return -1
		case x > y:
			return 1
		}
		return 0
	})
	return keys
}

// makeMap allocates a map into the settable map-typed field v and
// returns it.
func makeMap(v reflect.Value) reflect.Value {
	v.Set(reflect.MakeMap(v.Type()))
	return v
}
