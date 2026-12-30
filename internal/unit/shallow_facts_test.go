// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
	"encoding/gob"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"testing"

	"github.com/conductorone/plaid-lint/internal/gopls/facts"
)

func TestFactsManifestFiles(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "manifest.txt")
	content := "# comment\n\nexample.com/a=out/a.plaidfacts\nexample.com/b=out/b1.plaidfacts\nexample.com/b=out/b2.plaidfacts\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := FactsManifestFiles(path)
	if err != nil {
		t.Fatalf("FactsManifestFiles: %v", err)
	}
	if got["example.com/a"] != "out/a.plaidfacts" {
		t.Fatalf("a = %q, want out/a.plaidfacts", got["example.com/a"])
	}
	if got["example.com/b"] != "out/b2.plaidfacts" {
		t.Fatalf("b = %q, want out/b2.plaidfacts (later line wins)", got["example.com/b"])
	}
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2", len(got))
	}
}

func TestFactsManifestFiles_Malformed(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []string{"noequals\n", "=missingkey\n", "missingval=\n"} {
		path := filepath.Join(dir, "bad.txt")
		if err := os.WriteFile(path, []byte(tc), 0o644); err != nil {
			t.Fatal(err)
		}
		if _, err := FactsManifestFiles(path); err == nil {
			t.Fatalf("expected error for %q, got nil", tc)
		}
	}
}

type unitShallowFact string

func (*unitShallowFact) AFact()         {}
func (f *unitShallowFact) String() string { return string(*f) }

type testPkgImporter map[string]*types.Package

func (m testPkgImporter) Import(path string) (*types.Package, error) { return m[path], nil }

func TestDecodeDepFacts_ShallowManifestAndOverride(t *testing.T) {
	gob.Register(new(unitShallowFact))
	dir := t.TempDir()
	fset := token.NewFileSet()
	parse := func(name, src string) *ast.File {
		f, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	pkgC, err := (&types.Config{Importer: importer.Default()}).Check(
		"example.com/c", fset, []*ast.File{parse("c.go", "package c\ntype T struct{}\nfunc (T) M() {}\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impMap := map[string]*types.Package{"example.com/c": pkgC}
	pkgB, err := (&types.Config{Importer: testPkgImporter(impMap)}).Check(
		"example.com/b", fset, []*ast.File{parse("b.go", "package b\nimport \"example.com/c\"\nfunc New() c.T { return c.T{} }\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	impMap["example.com/b"] = pkgB
	pkgA, err := (&types.Config{Importer: testPkgImporter(impMap)}).Check(
		"example.com/a", fset, []*ast.File{parse("a.go", "package a\nimport \"example.com/b\"\nfunc Use() { b.New().M() }\n")}, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Write shallow fact files: C has fact on T.M; B has two versions
	// (manifest vs override) to verify deps.facts overrides facts_manifest.
	writeShallow := func(name string, pkg *types.Package, obj types.Object, val string) string {
		s, err := facts.NewDecoderFunc(pkg, func(string) *types.Package { return nil }).Decode(func(string) ([]byte, error) { return nil, nil })
		if err != nil {
			t.Fatal(err)
		}
		fv := unitShallowFact(val)
		if obj != nil {
			s.ExportObjectFact(obj, &fv)
		} else {
			s.ExportPackageFact(&fv)
		}
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, wrapFacts(s.EncodeShallow()), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	methodM := pkgC.Scope().Lookup("T").(*types.TypeName).Type().(*types.Named).Method(0)
	cFile := writeShallow("c.plaidfacts", pkgC, methodM, "indirect-c")
	bManifestFile := writeShallow("b-manifest.plaidfacts", pkgB, nil, "from-manifest")
	bOverrideFile := writeShallow("b-override.plaidfacts", pkgB, nil, "from-override")

	manifestPath := filepath.Join(dir, "facts.manifest")
	if err := os.WriteFile(manifestPath, []byte("example.com/c="+cFile+"\nexample.com/b="+bManifestFile+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := &Config{
		Deps: DepsConfig{
			FactsManifest: manifestPath,
			Facts:         map[string]string{"example.com/b": bOverrideFile},
		},
		Analysis: AnalysisConfig{ShallowFacts: true},
	}
	cp := &checkedPackage{pkg: pkgA, imports: impMap}
	set, err := decodeDepFacts(cfg, cp)
	if err != nil {
		t.Fatalf("decodeDepFacts: %v", err)
	}

	var gotC unitShallowFact
	if !set.ImportObjectFact(methodM, &gotC) || gotC != "indirect-c" {
		t.Fatalf("indirect C fact = %q, want indirect-c", gotC)
	}
	var gotB unitShallowFact
	if !set.ImportPackageFact(pkgB, &gotB) || gotB != "from-override" {
		t.Fatalf("overridden B fact = %q, want from-override", gotB)
	}
}
