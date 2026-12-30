// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package facts_test

import (
	"encoding/gob"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"testing"

	"github.com/conductorone/plaid-lint/internal/gopls/internal/facts"
)

type shallowTestFact string

func (*shallowTestFact) AFact()         {}
func (f *shallowTestFact) String() string { return string(*f) }

func TestShallowEncodeAndDecode_TransitiveMethodFact(t *testing.T) {
	gob.Register(new(shallowTestFact))
	fset := token.NewFileSet()
	parse := func(name, src string) *ast.File {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	// Package C defines type T with method M.
	pkgC, err := (&types.Config{Importer: importer.Default()}).Check(
		"example.com/c", fset, []*ast.File{parse("c.go", "package c\ntype T struct{}\nfunc (T) M() {}\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Package B imports C and exposes a function returning c.T.
	impMap := map[string]*types.Package{"example.com/c": pkgC}
	pkgB, err := (&types.Config{Importer: mapImporter(impMap)}).Check(
		"example.com/b", fset, []*ast.File{parse("b.go", "package b\nimport \"example.com/c\"\nfunc New() c.T { return c.T{} }\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impMap["example.com/b"] = pkgB

	// Package A imports only B, and calls b.New().M() (indirectly referencing c.T.M).
	pkgA, err := (&types.Config{Importer: mapImporter(impMap)}).Check(
		"example.com/a", fset, []*ast.File{parse("a.go", "package a\nimport \"example.com/b\"\nfunc Use() { b.New().M() }\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Export a fact on c.T.M in package C.
	setC, err := facts.NewDecoderFunc(pkgC, func(string) *types.Package { return nil }).Decode(func(string) ([]byte, error) { return nil, nil })
	if err != nil {
		t.Fatal(err)
	}
	objT := pkgC.Scope().Lookup("T").(*types.TypeName)
	methodM := objT.Type().(*types.Named).Method(0)
	fVal := shallowTestFact("from-c")
	setC.ExportObjectFact(methodM, &fVal)
	cShallow := setC.EncodeShallow()

	// Package B decodes C's shallow facts, exports nothing of its own, and encodes shallow.
	setB, err := facts.NewDecoderFunc(pkgB, func(p string) *types.Package { return impMap[p] }).DecodeFromGobFactsForPackages(
		[]string{"example.com/c"},
		func(p string) (facts.GobFacts, error) {
			if p == "example.com/c" {
				return facts.DecodeGobFacts(cShallow)
			}
			return facts.GobFacts{}, nil
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	var gotB shallowTestFact
	if !setB.ImportObjectFact(methodM, &gotB) || gotB != "from-c" {
		t.Fatalf("package B did not see fact from C: got %q", gotB)
	}
	// Shallow encode of B must NOT re-export C's method fact (so B's blob is empty).
	bShallow := setB.EncodeShallow()
	if len(bShallow) != 0 {
		t.Fatalf("EncodeShallow re-exported transitive fact: len=%d, want 0", len(bShallow))
	}
	// Contrast: deep Encode of B DOES re-export C's method fact.
	if bDeep := setB.Encode(); len(bDeep) == 0 {
		t.Fatalf("deep Encode expected to re-export C's method fact")
	}

	// Package A decodes shallow facts from all loaded imports (B and indirect C) and sees c.T.M's fact.
	blobs := map[string][]byte{
		"example.com/b": bShallow,
		"example.com/c": cShallow,
	}
	setA, err := facts.NewDecoderFunc(pkgA, func(p string) *types.Package { return impMap[p] }).DecodeFromGobFactsForPackages(
		[]string{"example.com/b", "example.com/c"},
		func(p string) (facts.GobFacts, error) {
			return facts.DecodeGobFacts(blobs[p])
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	var gotA shallowTestFact
	if !setA.ImportObjectFact(methodM, &gotA) || gotA != "from-c" {
		t.Fatalf("package A did not see indirect fact from C: got %q", gotA)
	}
}

type mapImporter map[string]*types.Package

func (m mapImporter) Import(path string) (*types.Package, error) {
	return m[path], nil
}
