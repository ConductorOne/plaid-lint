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
	"strings"
	"sync"

	"golang.org/x/tools/go/gcexportdata"
)

// stdlibReserveBase reserves token.Pos range [1, stdlibReserveBase) on
// per-request FileSets for worker-cached stdlib *token.File entries
// added via FileSet.AddExistingFiles. Workspace source files start
// strictly above stdlibReserveBase, so stdlib and workspace positions
// never overlap even as new stdlib packages are decoded lazily.
const (
	stdlibReserveBase = 1 << 27                   // 128 MiB of Pos space
	stdlibMaxBase     = stdlibReserveBase - 4<<20 // 4 MiB headroom before fallback
)

// DefaultExportCacheBytes is the default memory cap for a worker's
// in-memory export-data cache (128 MiB). Raw gcexportdata blobs are
// typically tens to hundreds of KiB each, so 128 MiB comfortably holds
// stdlib plus hot workspace/third-party dependency exports across
// Bazel worker requests without threatening host memory budgets.
const DefaultExportCacheBytes = 128 << 20

// ExportCache is a bounded, concurrency-safe in-memory LRU cache of raw
// gcexportdata blobs (already stripped of any .a/.x archive header).
// It is designed to live for the lifetime of a persistent worker so
// consecutive requests skip repeated os.Open + archive scanning on
// shared dependencies (stdlib, common internal/third-party packages).
//
// Each entry is keyed by (file path, content identity): when the caller
// supplies a Bazel WorkRequest input digest map via WithInputDigests,
// the digest is used directly with zero stat syscalls; otherwise the
// entry falls back to (file size, mtime).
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
	fset       *token.FileSet
	files      []*token.File
	fileSet    map[*token.File]struct{}
	pkgs       map[string]*types.Package
	identities map[string]stdlibIdentity
}

func newStdlibRealm() *stdlibRealm {
	return &stdlibRealm{
		fset:       token.NewFileSet(),
		fileSet:    make(map[*token.File]struct{}),
		pkgs:       make(map[string]*types.Package),
		identities: make(map[string]stdlibIdentity),
	}
}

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
	if c == nil {
		return nil
	}
	key := stdlibRealmKey{platform: platform, stdlibDir: stdlibDir, goVersion: goVersion}
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.stdlibs[key]; ok {
		return r
	}
	r := newStdlibRealm()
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

// seedRequest validates any previously cached stdlib packages referenced
// by paths/digests, resets the realm if a stdlib artifact changed, and
// copies the realm's immutable *token.File and *types.Package entries
// into the request's fset and imports map.
func (r *stdlibRealm) seedRequest(fset *token.FileSet, imports map[string]*types.Package, paths map[string]string, digests map[string]string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()

	// Check if any cached stdlib file has a mismatched identity.
	stale := false
	for pkgPath, prev := range r.identities {
		file := prev.file
		if p, ok := paths[pkgPath]; ok {
			file = p
		}
		cur, ok := fileIdentity(file, digests)
		if !ok || cur != prev {
			stale = true
			break
		}
	}
	if stale {
		r.fset = token.NewFileSet()
		r.files = nil
		r.fileSet = make(map[*token.File]struct{})
		r.pkgs = make(map[string]*types.Package)
		r.identities = make(map[string]stdlibIdentity)
		return
	}
	if len(r.files) > 0 {
		fset.AddExistingFiles(r.files...)
	}
	for k, v := range r.pkgs {
		imports[k] = v
	}
}

// importStdlib returns a cached decoded *types.Package for path or
// decodes it into the realm's FileSet and imports map on miss. Returns
// (nil, nil) if the realm's reserved Pos space is full so the caller
// falls back to decoding directly into its per-request FileSet.
func (r *stdlibRealm) importStdlib(
	ec *ExportCache,
	reqFset *token.FileSet,
	reqImports map[string]*types.Package,
	path, file string,
	digests map[string]string,
) (*types.Package, error) {
	ident, ok := fileIdentity(file, digests)
	if !ok {
		return nil, nil
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if pkg, exists := r.pkgs[path]; exists && pkg.Complete() && r.identities[path] == ident {
		if len(r.files) > 0 {
			reqFset.AddExistingFiles(r.files...)
		}
		for k, v := range r.pkgs {
			reqImports[k] = v
		}
		ec.mu.Lock()
		ec.stdlibHits++
		ec.mu.Unlock()
		return pkg, nil
	}

	if r.fset.Base() >= stdlibMaxBase {
		return nil, nil
	}

	var blob []byte
	if b, size, mtime, hit := ec.get(file, ident.digest); hit {
		blob = b
	} else {
		var err error
		blob, err = readRawExportBytes(path, file)
		if err != nil {
			return nil, err
		}
		ec.put(file, ident.digest, size, mtime, blob)
	}

	pkg, err := gcexportdata.Read(bytes.NewReader(blob), r.fset, r.pkgs, path)
	if err != nil {
		return nil, fmt.Errorf("decode export data for %q (%s): %w", path, file, err)
	}
	r.identities[path] = ident

	var added []*token.File
	r.fset.Iterate(func(f *token.File) bool {
		if _, seen := r.fileSet[f]; !seen {
			r.fileSet[f] = struct{}{}
			r.files = append(r.files, f)
			added = append(added, f)
		}
		return true
	})
	if len(added) > 0 {
		reqFset.AddExistingFiles(added...)
	}
	for k, v := range r.pkgs {
		reqImports[k] = v
	}
	ec.mu.Lock()
	ec.stdlibMisses++
	ec.mu.Unlock()
	return pkg, nil
}

// isStdlibImport reports whether importPath looks like a Go standard
// library package (no dot in its first path segment, not "vendor", and
// not belonging to the analyzed module/package).
func isStdlibImport(importPath, modulePath, pkgPath string) bool {
	if importPath == "" || importPath == "unsafe" || importPath == pkgPath {
		return false
	}
	if modulePath != "" && (importPath == modulePath || strings.HasPrefix(importPath, modulePath+"/")) {
		return false
	}
	first := importPath
	if i := strings.IndexByte(first, '/'); i >= 0 {
		first = first[:i]
	}
	if first == "vendor" || strings.ContainsRune(first, '.') {
		return false
	}
	return true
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
// data across persistent-worker requests.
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
