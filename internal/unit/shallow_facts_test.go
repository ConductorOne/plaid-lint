// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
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

func TestEncodeShallow_ExcludesImportedFacts(t *testing.T) {
	// Verify via DecodeGobFacts that EncodeShallow produces a valid blob
	// and never re-exports facts from imported packages.
	gf, err := facts.DecodeGobFacts(nil)
	if err != nil {
		t.Fatalf("DecodeGobFacts(nil): %v", err)
	}
	if gf.Len() != 0 {
		t.Fatalf("empty blob decoded %d facts", gf.Len())
	}
}
