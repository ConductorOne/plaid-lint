// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
	"go/ast"
	"testing"

	"golang.org/x/tools/go/analysis"

	"github.com/conductorone/plaid-lint/internal/config"
	"github.com/conductorone/plaid-lint/internal/exclusion"
)

type dummyUnitFact struct{}

func (*dummyUnitFact) AFact() {}

func TestPruneExcludedRoots_SkipsFactlessAndPromotesFactProducers(t *testing.T) {
	factProducer := &analysis.Analyzer{
		Name:      "factprod",
		Doc:       "produces a fact",
		FactTypes: []analysis.Fact{(*dummyUnitFact)(nil)},
	}
	excludedFactless := &analysis.Analyzer{
		Name:     "gosec",
		Doc:      "factless analyzer excluded on test files",
		Requires: []*analysis.Analyzer{factProducer},
	}
	excludedWithFacts := &analysis.Analyzer{
		Name:      "unused",
		Doc:       "fact-producing analyzer must not be pruned",
		FactTypes: []analysis.Fact{(*dummyUnitFact)(nil)},
	}
	kept := &analysis.Analyzer{
		Name: "errcheck",
		Doc:  "not excluded on test files",
	}

	cfg := config.NewDefault()
	cfg.Linters.Exclusions.Generated = config.GeneratedModeDisable
	cfg.Linters.Exclusions.Rules = []config.ExcludeRule{
		{BaseRule: config.BaseRule{Linters: []string{"gosec", "unused"}, Path: `_test\.go$`}},
	}
	filter, err := exclusion.NewFilter(cfg, "/repo", nil)
	if err != nil {
		t.Fatalf("NewFilter: %v", err)
	}

	roots := []analyzerEntry{
		{linter: "gosec", analyzer: excludedFactless},
		{linter: "unused", analyzer: excludedWithFacts},
		{linter: "errcheck", analyzer: kept},
	}
	got := pruneExcludedRoots(roots, filter, []string{"/repo/pkg/a/a_test.go"})

	byName := make(map[string]analyzerEntry, len(got))
	for _, r := range got {
		byName[r.analyzer.Name] = r
	}
	if _, ok := byName["gosec"]; ok {
		t.Error("expected excluded fact-less root gosec to be pruned")
	}
	if fp, ok := byName["factprod"]; !ok {
		t.Error("expected transitive fact producer factprod to be promoted")
	} else if !fp.factsOnly {
		t.Error("expected promoted fact producer factprod to have factsOnly=true")
	}
	if _, ok := byName["unused"]; !ok {
		t.Error("expected fact-producing root unused to be retained")
	}
	if _, ok := byName["errcheck"]; !ok {
		t.Error("expected non-excluded root errcheck to be retained")
	}
}

func TestGosecFiles_SkipsExcludedTestFilesInMixedArchive(t *testing.T) {
	fProd := &ast.File{Name: ast.NewIdent("p")}
	fTest := &ast.File{Name: ast.NewIdent("p")}
	cp := &checkedPackage{
		goFiles: []string{"/repo/pkg/a/a.go", "/repo/pkg/a/a_test.go"},
		files:   []*ast.File{fProd, fTest},
	}

	t.Run("strips_test_files_when_all_tests_excluded", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.Linters.Exclusions.Generated = config.GeneratedModeDisable
		cfg.Linters.Exclusions.Rules = []config.ExcludeRule{
			{BaseRule: config.BaseRule{Linters: []string{"gosec"}, Path: `_test\.go$`}},
		}
		filter, err := exclusion.NewFilter(cfg, "/repo", nil)
		if err != nil {
			t.Fatalf("NewFilter: %v", err)
		}
		got := gosecFiles(cp, filter)
		if len(got) != 1 || got[0] != fProd {
			t.Fatalf("gosecFiles() returned %d files, want only production file", len(got))
		}
	})

	t.Run("keeps_all_files_when_rule_has_text_predicate", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.Linters.Exclusions.Generated = config.GeneratedModeDisable
		cfg.Linters.Exclusions.Rules = []config.ExcludeRule{
			{BaseRule: config.BaseRule{Linters: []string{"gosec"}, Path: `_test\.go$`, Text: `G304`}},
		}
		filter, err := exclusion.NewFilter(cfg, "/repo", nil)
		if err != nil {
			t.Fatalf("NewFilter: %v", err)
		}
		got := gosecFiles(cp, filter)
		if len(got) != 2 {
			t.Fatalf("gosecFiles() returned %d files, want 2", len(got))
		}
	})

	t.Run("keeps_all_files_when_no_exclusion", func(t *testing.T) {
		cfg := config.NewDefault()
		cfg.Linters.Exclusions.Generated = config.GeneratedModeDisable
		filter, err := exclusion.NewFilter(cfg, "/repo", nil)
		if err != nil {
			t.Fatalf("NewFilter: %v", err)
		}
		got := gosecFiles(cp, filter)
		if len(got) != 2 {
			t.Fatalf("gosecFiles() returned %d files, want 2", len(got))
		}
	})
}
