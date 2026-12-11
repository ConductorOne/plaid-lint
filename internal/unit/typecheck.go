// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"go/types"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
)

// checkedPackage bundles everything the analyzer executor needs about
// the type-checked package under analysis.
type checkedPackage struct {
	fset      *token.FileSet
	files     []*ast.File
	pkg       *types.Package
	info      *types.Info
	sizes     types.Sizes
	imports   map[string]*types.Package // shared gcexportdata package map
	typeErrs  []types.Error
	parseErrs []error // scanner.ErrorList entries, one per file at most

	// goFiles are the source paths actually analyzed, post
	// constraint- and test-filtering — the package's file-set
	// identity for the SARIF run properties and the collect
	// supersede rule.
	goFiles []string

	// ignoredFiles are declared sources excluded by build
	// constraints; merged into analysis.Pass.IgnoredFiles alongside
	// any config-declared ignored files.
	ignoredFiles []string
}

// compiles reports whether the package parsed and type-checked
// cleanly. Analyzers without RunDespiteErrors only run when true.
func (p *checkedPackage) compiles() bool {
	return len(p.typeErrs) == 0 && len(p.parseErrs) == 0
}

// exportDataImporter resolves import paths through the importcfg map,
// reading gc export data lazily and memoizing through the shared
// imports map (which gcexportdata also uses to canonicalize transitive
// package references).
type exportDataImporter struct {
	fset  *token.FileSet
	paths map[string]string // importpath -> export data file

	// stdlibDir optionally resolves import paths absent from paths:
	// <stdlibDir>/<goos>_<goarch>/<importpath>.a — the layout of
	// rules_go's compiled stdlib tree (and a classic GOPATH/pkg).
	stdlibDir    string
	platform     string // "<goos>_<goarch>"
	exportCache  *ExportCache
	stdlibRealm  *stdlibRealm
	seededStdlib map[string]bool
	countedHits  map[string]bool
	inputDigests map[string]string

	mu      sync.Mutex
	imports map[string]*types.Package

	// infraErrs collects failures reading or decoding files the
	// importcfg DECLARED. Those are broken action inputs (a wiring
	// bug, a corrupt artifact), not properties of the source under
	// analysis — they must fail the action rather than surface as
	// `typecheck` findings, or a facts_only action would go green
	// with an empty fact set and silently lose downstream findings.
	// A path simply missing from the importcfg stays a type error:
	// that is what a source file importing an undeclared package
	// legitimately looks like.
	infraErrs []error
}

func (imp *exportDataImporter) Import(path string) (*types.Package, error) {
	if path == "unsafe" {
		return types.Unsafe, nil
	}
	imp.mu.Lock()
	defer imp.mu.Unlock()
	if pkg, ok := imp.imports[path]; ok && pkg.Complete() {
		if imp.seededStdlib[path] && !imp.countedHits[path] {
			if imp.countedHits == nil {
				imp.countedHits = make(map[string]bool)
			}
			imp.countedHits[path] = true
			imp.exportCache.mu.Lock()
			imp.exportCache.stdlibHits++
			imp.exportCache.mu.Unlock()
		}
		return pkg, nil
	}
	file, ok := imp.paths[path]
	resolvedFromStdlib := false
	if !ok && imp.stdlibDir != "" {
		candidate := filepath.Join(imp.stdlibDir, imp.platform, filepath.FromSlash(path)+".a")
		if _, err := os.Stat(candidate); err == nil {
			file, ok = candidate, true
			resolvedFromStdlib = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("package %q not named by importcfg", path)
	}
	if resolvedFromStdlib && imp.stdlibRealm != nil {
		pkg, err := imp.stdlibRealm.importStdlib(imp.exportCache, imp.fset, imp.imports, path, file, imp.inputDigests)
		if err != nil {
			imp.infraErrs = append(imp.infraErrs, err)
			return nil, err
		}
		if pkg != nil {
			return pkg, nil
		}
	}
	pkg, err := readExportFileCached(imp.fset, imp.imports, path, file, imp.exportCache, imp.inputDigests)
	if err != nil {
		imp.infraErrs = append(imp.infraErrs, err)
		return nil, err
	}
	return pkg, nil
}

// path, memoizing through imports.
//
// Two encodings are accepted, told apart by their leading bytes:
// compiler output — a package archive (rules_go .x, `go list -export`,
// a compiled stdlib .a) or an object file — whose export section
// gcexportdata.NewReader locates, the same tolerance nogo's importer
// has; and raw gcexportdata as `plaid-lint unit` (out.export) and
// `plaid-lint stdlib` write it, which gcexportdata.Read consumes
// directly. Neither raw format can begin with an archive or object
// header, so the sniff is unambiguous.
func readExportFile(fset *token.FileSet, imports map[string]*types.Package, path, file string) (*types.Package, error) {
	return readExportFileCached(fset, imports, path, file, nil, nil)
}

func readExportFileCached(fset *token.FileSet, imports map[string]*types.Package, path, file string, cache *ExportCache, digests map[string]string) (*types.Package, error) {
	var digest string
	if len(digests) > 0 {
		digest = digests[file]
	}
	if cache != nil {
		if blob, size, mtime, hit := cache.get(file, digest); hit {
			pkg, err := gcexportdata.Read(bytes.NewReader(blob), fset, imports, path)
			if err != nil {
				return nil, fmt.Errorf("decode export data for %q (%s): %w", path, file, err)
			}
			return pkg, nil
		} else {
			blob, err := readRawExportBytes(path, file)
			if err != nil {
				return nil, err
			}
			cache.put(file, digest, size, mtime, blob)
			pkg, err := gcexportdata.Read(bytes.NewReader(blob), fset, imports, path)
			if err != nil {
				return nil, fmt.Errorf("decode export data for %q (%s): %w", path, file, err)
			}
			return pkg, nil
		}
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open export data for %q: %w", path, err)
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var r io.Reader = br
	if head, _ := br.Peek(len(objectHeader)); isCompilerOutput(head) {
		r, err = gcexportdata.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("export data for %q (%s): %w", path, file, err)
		}
	}
	pkg, err := gcexportdata.Read(r, fset, imports, path)
	if err != nil {
		return nil, fmt.Errorf("decode export data for %q (%s): %w", path, file, err)
	}
	return pkg, nil
}

func readRawExportBytes(path, file string) ([]byte, error) {
	f, err := os.Open(file)
	if err != nil {
		return nil, fmt.Errorf("open export data for %q: %w", path, err)
	}
	defer f.Close()
	br := bufio.NewReader(f)
	var r io.Reader = br
	if head, _ := br.Peek(len(objectHeader)); isCompilerOutput(head) {
		r, err = gcexportdata.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("export data for %q (%s): %w", path, file, err)
		}
	}
	blob, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read export data for %q (%s): %w", path, file, err)
	}
	return blob, nil
}

const (
	archiveHeader = "!<arch>\n"
	objectHeader  = "go object "
)

// isCompilerOutput reports whether head starts like a package archive
// or a Go object file rather than raw gcexportdata.
func isCompilerOutput(head []byte) bool {
	return bytes.HasPrefix(head, []byte(archiveHeader)) || bytes.HasPrefix(head, []byte(objectHeader))
}

// typecheck parses and type-checks the package described by cfg.
// Parse and type errors are collected, not returned: a package that
// fails to compile is a valid analysis subject (typecheck findings)
// — only infrastructure problems (unreadable files) are errors.
func typecheck(ctx context.Context, cfg *Config) (*checkedPackage, error) {
	fset := token.NewFileSet()
	exportCache, inputDigests := exportCacheFromContext(ctx)
	platform := cfg.Package.GOOS + "_" + cfg.Package.GOARCH
	var realm *stdlibRealm
	if exportCache != nil && cfg.Deps.StdlibDir != "" {
		realm = exportCache.stdlibRealmFor(platform, cfg.Deps.StdlibDir, cfg.Package.GoVersion)
		// Reserve [1, stdlibReserveBase) for worker-cached stdlib *token.File
		// entries added via AddExistingFiles so workspace source positions
		// never overlap stdlib positions.
		fset.AddFile("", stdlibReserveBase, 0)
	}
	cp := &checkedPackage{fset: fset}
	// Build-constraint filtering mirrors the rules_go compile
	// builder's file selection (see filterByConstraints): it runs
	// before parsing — and therefore before the test filter below —
	// so excluded files contribute neither declarations nor goFiles
	// identity. A package whose files are ALL excluded proceeds like
	// an empty-after-test-filter one: no findings, empty facts.
	srcs, ignored, err := filterByConstraints(&cfg.Package)
	if err != nil {
		return nil, err
	}
	cp.ignoredFiles = ignored

	type parsedFile struct {
		f        *ast.File
		parseErr error
		infraErr error
	}
	parsed := make([]parsedFile, len(srcs))
	parseOne := func(i int, name string) {
		// ParseComments: nolint directives and several analyzers need
		// them. No SkipObjectResolution: some analyzers still consult
		// ast.Object scopes.
		f, err := parser.ParseFile(fset, name, nil, parser.ParseComments)
		if err != nil {
			if f == nil {
				// Unreadable file or catastrophic parse failure with
				// no partial AST: distinguish I/O problems
				// (infrastructure) from syntax errors (findings).
				if _, statErr := os.Stat(name); statErr != nil {
					parsed[i].infraErr = fmt.Errorf("unit: source %s: %w", name, statErr)
					return
				}
			}
			parsed[i].parseErr = err
		}
		parsed[i].f = f
	}
	if len(srcs) <= 1 {
		for i, name := range srcs {
			parseOne(i, name)
		}
	} else {
		workers := runtime.GOMAXPROCS(0)
		if workers < 1 {
			workers = 1
		}
		if workers > len(srcs) {
			workers = len(srcs)
		}
		jobs := make(chan int, len(srcs))
		for i := range srcs {
			jobs <- i
		}
		close(jobs)
		var wg sync.WaitGroup
		wg.Add(workers)
		for range workers {
			go func() {
				defer wg.Done()
				for i := range jobs {
					parseOne(i, srcs[i])
				}
			}()
		}
		wg.Wait()
	}

	for i, name := range srcs {
		pf := parsed[i]
		if pf.infraErr != nil {
			return nil, pf.infraErr
		}
		if pf.parseErr != nil {
			cp.parseErrs = append(cp.parseErrs, pf.parseErr)
			if pf.f == nil {
				continue
			}
		}
		// Test filtering mirrors the rules_go compile builder's
		// applyTestFilter: a go_test's declared sources span the
		// internal and external test packages, and each archive keeps
		// only the files whose package clause matches its side of the
		// _test suffix split.
		if pf.f.Name != nil {
			isTestPkg := strings.HasSuffix(pf.f.Name.Name, "_test")
			switch cfg.Package.TestFilter {
			case "only":
				if !isTestPkg {
					continue
				}
			case "exclude":
				if isTestPkg {
					continue
				}
			}
		}
		cp.files = append(cp.files, pf.f)
		cp.goFiles = append(cp.goFiles, name)
	}
	paths := map[string]string{}
	if cfg.Deps.Importcfg != "" {
		var err error
		paths, err = parseImportcfg(cfg.Deps.Importcfg)
		if err != nil {
			return nil, err
		}
	}
	imports := make(map[string]*types.Package)
	var seededStdlib map[string]bool
	if realm != nil {
		seededStdlib = realm.seedRequest(fset, imports, inputDigests)
	}
	imp := &exportDataImporter{
		fset:         fset,
		paths:        paths,
		stdlibDir:    cfg.Deps.StdlibDir,
		platform:     platform,
		exportCache:  exportCache,
		stdlibRealm:  realm,
		seededStdlib: seededStdlib,
		inputDigests: inputDigests,
		imports:      imports,
	}
	cp.imports = imp.imports
	sizes := types.SizesFor("gc", cfg.Package.GOARCH)
	if sizes == nil {
		return nil, fmt.Errorf("unit: unknown GOARCH %q", cfg.Package.GOARCH)
	}
	cp.sizes = sizes

	tcfg := &types.Config{
		Importer: imp,
		Sizes:    sizes,
		Error: func(err error) {
			if te, ok := err.(types.Error); ok {
				cp.typeErrs = append(cp.typeErrs, te)
			}
		},
	}
	if v := cfg.Package.GoVersion; v != "" {
		tcfg.GoVersion = "go" + v
	}

	info := &types.Info{
		Types:        make(map[ast.Expr]types.TypeAndValue),
		Instances:    make(map[*ast.Ident]types.Instance),
		Defs:         make(map[*ast.Ident]types.Object),
		Uses:         make(map[*ast.Ident]types.Object),
		Implicits:    make(map[ast.Node]types.Object),
		Selections:   make(map[*ast.SelectorExpr]*types.Selection),
		Scopes:       make(map[ast.Node]*types.Scope),
		FileVersions: make(map[*ast.File]string),
	}
	cp.info = info

	pkg := types.NewPackage(cfg.Package.Path, packageName(cp.files, cfg.Package.Path))
	checker := types.NewChecker(tcfg, fset, pkg, info)
	// Checker.Files returns the first error; every error already
	// arrived through tcfg.Error, so the return is redundant here.
	_ = checker.Files(cp.files)
	cp.pkg = pkg

	// Broken DECLARED inputs fail the action (see infraErrs). This is
	// checked after Files so every importer failure is collected, and
	// takes precedence over the typecheck-findings path: type errors
	// caused by an unreadable artifact are not source findings.
	if len(imp.infraErrs) > 0 {
		return nil, fmt.Errorf("unit: broken action inputs: %w", errors.Join(imp.infraErrs...))
	}

	return cp, nil
}

// packageName extracts the package clause name from the first parsed
// file, falling back to the import path's base segment when no file
// parsed (the checker still needs a named package to hang errors on).
func packageName(files []*ast.File, importPath string) string {
	for _, f := range files {
		if f != nil && f.Name != nil && f.Name.Name != "" {
			return f.Name.Name
		}
	}
	if i := lastSlash(importPath); i >= 0 {
		return importPath[i+1:]
	}
	return importPath
}

func lastSlash(s string) int {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return i
		}
	}
	return -1
}

// parseErrorDiagnostics flattens scanner.ErrorList entries so each
// syntax error surfaces as its own diagnostic.
func parseErrorDiagnostics(errs []error) []positionedError {
	var out []positionedError
	for _, err := range errs {
		switch e := err.(type) {
		case scanner.ErrorList:
			for _, item := range e {
				out = append(out, positionedError{pos: item.Pos, msg: item.Msg})
			}
		case *scanner.Error:
			out = append(out, positionedError{pos: e.Pos, msg: e.Msg})
		default:
			out = append(out, positionedError{msg: err.Error()})
		}
	}
	return out
}

// positionedError is a (position, message) pair independent of the
// error's concrete type.
type positionedError struct {
	pos token.Position
	msg string
}
