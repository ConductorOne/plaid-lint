// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
	"bytes"
	"container/list"
	"context"
	"fmt"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
)

// DefaultExportCacheBytes is the default memory cap for a worker's
// in-memory export-data cache (128 MiB). Raw gcexportdata blobs are
// typically tens to hundreds of KiB each, so 128 MiB comfortably holds
// stdlib plus hot workspace/third-party dependency exports across
// Bazel worker requests without threatening host memory budgets.
const DefaultExportCacheBytes = 128 << 20

// stdlibReserveBase reserves token.Pos range [1, stdlibReserveBase) on
// per-request FileSets for worker-cached stdlib *token.File entries
// added via FileSet.AddExistingFiles. Workspace source files start
// strictly above stdlibReserveBase, so stdlib and workspace positions
// never overlap. All of Go's standard library uses ~115 MiB of Pos
// space under x/tools' fakeFileSet; 512 MiB leaves wide headroom while
// fitting comfortably in positive 32-bit int as well as 64-bit.
const stdlibReserveBase = 1 << 29 // 512 MiB of Pos space

type stdlibRealmKey struct {
	platform  string
	stdlibDir string
	goVersion string
}

type stdlibIdentity struct {
	file   string
	digest string
	size   int64
	mtime  int64
}

type stdlibRealm struct {
	mu         sync.Mutex
	platform   string
	stdlibDir  string
	fset       *token.FileSet
	files      []*token.File
	fileSet    map[*token.File]struct{}
	pkgs       map[string]*types.Package
	identities map[string]stdlibIdentity
}

func newStdlibRealm(platform, stdlibDir string) *stdlibRealm {
	return &stdlibRealm{
		platform:   platform,
		stdlibDir:  stdlibDir,
		fset:       token.NewFileSet(),
		fileSet:    make(map[*token.File]struct{}),
		pkgs:       make(map[string]*types.Package),
		identities: make(map[string]stdlibIdentity),
	}
}

func (r *stdlibRealm) resetLocked() {
	r.fset = token.NewFileSet()
	r.files = nil
	r.fileSet = make(map[*token.File]struct{})
	r.pkgs = make(map[string]*types.Package)
	r.identities = make(map[string]stdlibIdentity)
}

func (r *stdlibRealm) stdlibFile(importPath string) (string, bool) {
	if r.stdlibDir == "" {
		return "", false
	}
	candidate := filepath.Join(r.stdlibDir, r.platform, filepath.FromSlash(importPath)+".a")
	if _, err := os.Stat(candidate); err == nil {
		return candidate, true
	}
	return "", false
}

// ExportCache is a bounded, concurrency-safe in-memory LRU cache of raw
// gcexportdata blobs (already stripped of any .a/.x archive header)
// plus per-(platform, stdlibDir, goVersion) decoded stdlib realms.
// It is designed to live for the lifetime of a persistent worker so
// consecutive requests skip repeated os.Open, archive scanning, and
// stdlib gcexportdata.Read decoding on shared dependencies.
//
// Each entry is keyed by (file path, content identity): when the caller
// supplies a Bazel WorkRequest input digest map via WithInputDigests,
// the digest is used directly with zero stat syscalls; otherwise the
// entry falls back to (file size, mtime).
type ExportCache struct {
	maxBytes int64

	mu           sync.Mutex
	curBytes     int64
	order        *list.List // front = MRU, back = LRU
	entries      map[string]*list.Element
	hits         int64
	misses       int64
	stdlibs      map[stdlibRealmKey]*stdlibRealm
	stdlibHits   int64
	stdlibMisses int64
}

type exportCacheEntry struct {
	file   string
	digest string // non-empty when validated by WorkRequest input digest
	size   int64
	mtime  int64
	data   []byte
}

// NewExportCache constructs an ExportCache capped at maxBytes. A
// non-positive maxBytes uses DefaultExportCacheBytes.
func NewExportCache(maxBytes int64) *ExportCache {
	if maxBytes <= 0 {
		maxBytes = DefaultExportCacheBytes
	}
	return &ExportCache{
		maxBytes: maxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		stdlibs:  make(map[stdlibRealmKey]*stdlibRealm),
	}
}

// Stats returns cumulative raw-export (hits, misses) for tests and diagnostics.
func (c *ExportCache) Stats() (hits, misses int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
}

// StdlibStats returns cumulative decoded-stdlib-package (hits, misses).
func (c *ExportCache) StdlibStats() (hits, misses int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stdlibHits, c.stdlibMisses
}

func (c *ExportCache) stdlibRealmFor(platform, stdlibDir, goVersion string) *stdlibRealm {
	if c == nil || stdlibDir == "" {
		return nil
	}
	key := stdlibRealmKey{platform: platform, stdlibDir: stdlibDir, goVersion: goVersion}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.stdlibs[key]; ok {
		return r
	}
	r := newStdlibRealm(platform, stdlibDir)
	c.stdlibs[key] = r
	return r
}

func fileIdentity(file string, digests map[string]string) (stdlibIdentity, bool) {
	if len(digests) > 0 {
		if d := digests[file]; d != "" {
			return stdlibIdentity{file: file, digest: d}, true
		}
	}
	fi, err := os.Stat(file)
	if err != nil {
		return stdlibIdentity{}, false
	}
	return stdlibIdentity{
		file:  file,
		size:  fi.Size(),
		mtime: fi.ModTime().UnixNano(),
	}, true
}

// isClosedComplete reports whether pkg and every package transitively
// reachable via pkg.Imports() (excluding unsafe) are Complete. Only
// closed-complete subgraphs are ever exposed from stdlibRealm so a
// request-local gcexportdata.Read can never mutate a shared realm
// *types.Package in place.
func isClosedComplete(pkg *types.Package, seen map[*types.Package]bool) bool {
	if pkg == nil || pkg == types.Unsafe {
		return true
	}
	if !pkg.Complete() {
		return false
	}
	if seen[pkg] {
		return true
	}
	seen[pkg] = true
	for _, imp := range pkg.Imports() {
		if !isClosedComplete(imp, seen) {
			return false
		}
	}
	return true
}

// collectCompleteClosure returns pkg and all transitive Imports() (excluding
// unsafe) if every package in the closure is Complete, or ok=false otherwise.
func collectCompleteClosure(pkg *types.Package) ([]*types.Package, bool) {
	if pkg == nil || !pkg.Complete() {
		return nil, false
	}
	seen := make(map[*types.Package]bool)
	if !isClosedComplete(pkg, seen) {
		return nil, false
	}
	out := make([]*types.Package, 0, len(seen))
	for p := range seen {
		out = append(out, p)
	}
	return out, true
}

func (r *stdlibRealm) collectNewFilesLocked() ([]*token.File, bool) {
	var added []*token.File
	overflow := false
	r.fset.Iterate(func(f *token.File) bool {
		if f.Base()+f.Size() >= stdlibReserveBase {
			overflow = true
			return false
		}
		if _, seen := r.fileSet[f]; !seen {
			added = append(added, f)
		}
		return true
	})
	if overflow || r.fset.Base() >= stdlibReserveBase {
		return nil, false
	}
	for _, f := range added {
		r.fileSet[f] = struct{}{}
		r.files = append(r.files, f)
	}
	return added, true
}

// seedRequest validates previously cached stdlib packages against
// digests/stat, resets the realm if any stdlib artifact changed, and
// seeds reqFset and reqImports with ONLY closed-complete stdlib
// packages so request-local decodes never mutate shared realm state.
func (r *stdlibRealm) seedRequest(reqFset *token.FileSet, reqImports map[string]*types.Package, digests map[string]string) map[string]bool {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	if r.fset.Base() >= stdlibReserveBase {
		r.resetLocked()
		return nil
	}
	for _, prev := range r.identities {
		cur, ok := fileIdentity(prev.file, digests)
		if !ok || cur != prev {
			r.resetLocked()
			return nil
		}
	}
	seeded := make(map[string]bool, len(r.pkgs))
	for path, pkg := range r.pkgs {
		if _, ok := collectCompleteClosure(pkg); ok {
			reqImports[path] = pkg
			seeded[path] = true
		}
	}
	if len(seeded) > 0 && len(r.files) > 0 {
		reqFset.AddExistingFiles(r.files...)
	}
	return seeded
}

// importStdlib returns a cached decoded *types.Package for path (which
// MUST have been resolved from r.stdlibDir) or decodes path plus its
// transitive stdlib dependencies into the realm.
//
// Returns (nil, nil) — signalling the caller to fall back cleanly to
// decoding directly into its per-request FileSet/imports map — when:
//   - reqImports already contains a package (even an incomplete partial)
//     for path or any of its transitive dependencies with a different
//     *types.Package pointer (preserving pointer identity),
//   - the realm's FileSet would overflow stdlibReserveBase, or
//   - path's transitive dependency closure cannot be completed entirely
//     within stdlibDir.
func (r *stdlibRealm) importStdlib(
	ec *ExportCache,
	reqFset *token.FileSet,
	reqImports map[string]*types.Package,
	path, file string,
	digests map[string]string,
) (*types.Package, error) {
	// If an earlier non-stdlib decode already created a request-local
	// partial *types.Package for path, let the caller complete it in place
	// rather than introducing a second *types.Package instance.
	if existing, ok := reqImports[path]; ok && !existing.Complete() {
		return nil, nil
	}

	ident, ok := fileIdentity(file, digests)
	if !ok {
		return nil, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.fset.Base() >= stdlibReserveBase {
		return nil, nil
	}

	// Fast path: already decoded and closed-complete in the realm.
	if pkg, exists := r.pkgs[path]; exists && r.identities[path] == ident {
		if closure, ok := collectCompleteClosure(pkg); ok {
			if hasPointerConflict(reqImports, closure) {
				return nil, nil
			}
			if len(r.files) > 0 {
				reqFset.AddExistingFiles(r.files...)
			}
			for _, p := range closure {
				reqImports[p.Path()] = p
			}
			ec.mu.Lock()
			ec.stdlibHits++
			ec.mu.Unlock()
			return pkg, nil
		}
	}

	// Decode path and transitively complete any stdlib stubs it introduced
	// into r.pkgs so the exposed subgraph is closed-complete.
	if err := r.decodeRecursiveLocked(ec, path, file, ident, digests); err != nil {
		return nil, err
	}

	if _, fits := r.collectNewFilesLocked(); !fits {
		// Decoding crossed stdlibReserveBase. Reset the realm and let the
		// caller decode into its own FileSet instead of risking an overlap
		// panic in AddExistingFiles.
		r.resetLocked()
		return nil, nil
	}

	pkg := r.pkgs[path]
	closure, complete := collectCompleteClosure(pkg)
	if !complete || hasPointerConflict(reqImports, closure) {
		return nil, nil
	}

	if len(r.files) > 0 {
		reqFset.AddExistingFiles(r.files...)
	}
	for _, p := range closure {
		reqImports[p.Path()] = p
	}
	ec.mu.Lock()
	ec.stdlibMisses++
	ec.mu.Unlock()
	return pkg, nil
}

func hasPointerConflict(reqImports map[string]*types.Package, closure []*types.Package) bool {
	for _, p := range closure {
		if existing, ok := reqImports[p.Path()]; ok && existing != p {
			return true
		}
	}
	return false
}

func (r *stdlibRealm) decodeRecursiveLocked(
	ec *ExportCache,
	rootPath, rootFile string,
	rootIdent stdlibIdentity,
	digests map[string]string,
) error {
	type workItem struct {
		path  string
		file  string
		ident stdlibIdentity
	}
	queue := []workItem{{path: rootPath, file: rootFile, ident: rootIdent}}
	attempted := map[string]bool{rootPath: true}

	for len(queue) > 0 {
		item := queue[0]
		queue = queue[1:]

		if p, ok := r.pkgs[item.path]; ok && p.Complete() && r.identities[item.path] == item.ident {
			continue
		}
		if r.fset.Base() >= stdlibReserveBase {
			return nil
		}

		var blob []byte
		if b, size, mtime, hit := ec.get(item.file, item.ident.digest); hit {
			blob = b
		} else {
			var err error
			blob, err = readRawExportBytes(item.path, item.file)
			if err != nil {
				return err
			}
			ec.put(item.file, item.ident.digest, size, mtime, blob)
		}

		pkg, err := gcexportdata.Read(bytes.NewReader(blob), r.fset, r.pkgs, item.path)
		if err != nil {
			return fmt.Errorf("decode export data for %q (%s): %w", item.path, item.file, err)
		}
		r.identities[item.path] = item.ident

		for _, imp := range pkg.Imports() {
			if imp == nil || imp == types.Unsafe || imp.Complete() {
				continue
			}
			ip := imp.Path()
			if attempted[ip] {
				continue
			}
			attempted[ip] = true
			depFile, ok := r.stdlibFile(ip)
			if !ok {
				continue
			}
			depIdent, ok := fileIdentity(depFile, digests)
			if !ok {
				continue
			}
			queue = append(queue, workItem{path: ip, file: depFile, ident: depIdent})
		}
	}
	return nil
}

// get returns the cached raw gcexportdata bytes for file if present and
// still valid against either digest (when non-empty) or os.Stat
// (size + mtime). Returns (nil, size, mtime, false) on miss.
func (c *ExportCache) get(file, digest string) ([]byte, int64, int64, bool) {
	if c == nil {
		return nil, 0, 0, false
	}
	var size, mtime int64
	if digest == "" {
		fi, err := os.Stat(file)
		if err != nil {
			return nil, 0, 0, false
		}
		size = fi.Size()
		mtime = fi.ModTime().UnixNano()
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[file]
	if !ok {
		c.misses++
		return nil, size, mtime, false
	}
	ent := elem.Value.(*exportCacheEntry)
	matched := false
	if digest != "" {
		matched = ent.digest == digest
	} else {
		matched = ent.digest == "" && ent.size == size && ent.mtime == mtime
	}
	if !matched {
		c.misses++
		return nil, size, mtime, false
	}
	c.order.MoveToFront(elem)
	c.hits++
	return ent.data, size, mtime, true
}

// put stores data under file, evicting LRU entries as needed to stay
// within maxBytes. Blobs larger than maxBytes are not cached.
func (c *ExportCache) put(file, digest string, size, mtime int64, data []byte) {
	if c == nil || len(data) == 0 || int64(len(data)) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[file]; ok {
		old := elem.Value.(*exportCacheEntry)
		c.curBytes -= int64(len(old.data))
		old.digest = digest
		old.size = size
		old.mtime = mtime
		old.data = data
		c.curBytes += int64(len(data))
		c.order.MoveToFront(elem)
	} else {
		ent := &exportCacheEntry{
			file:   file,
			digest: digest,
			size:   size,
			mtime:  mtime,
			data:   data,
		}
		elem := c.order.PushFront(ent)
		c.entries[file] = elem
		c.curBytes += int64(len(data))
	}
	for c.curBytes > c.maxBytes && c.order.Len() > 0 {
		back := c.order.Back()
		c.order.Remove(back)
		old := back.Value.(*exportCacheEntry)
		delete(c.entries, old.file)
		c.curBytes -= int64(len(old.data))
	}
}

type exportCacheCtxKey struct{}
type inputDigestsCtxKey struct{}

// WithExportCache attaches cache to ctx so unit.Run reuses raw export
// data and decoded stdlib packages across persistent-worker requests.
func WithExportCache(ctx context.Context, cache *ExportCache) context.Context {
	if cache == nil {
		return ctx
	}
	return context.WithValue(ctx, exportCacheCtxKey{}, cache)
}

// WithInputDigests attaches a per-request map of input path -> content
// digest (from Bazel's WorkRequest.Inputs) to ctx so ExportCache can
// validate entries without stat syscalls.
func WithInputDigests(ctx context.Context, digests map[string]string) context.Context {
	if len(digests) == 0 {
		return ctx
	}
	return context.WithValue(ctx, inputDigestsCtxKey{}, digests)
}

func exportCacheFromContext(ctx context.Context) (*ExportCache, map[string]string) {
	if ctx == nil {
		return nil, nil
	}
	ec, _ := ctx.Value(exportCacheCtxKey{}).(*ExportCache)
	digests, _ := ctx.Value(inputDigestsCtxKey{}).(map[string]string)
	return ec, digests
}
