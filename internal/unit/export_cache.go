// Copyright 2026 The plaid-lint Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package unit

import (
	"container/list"
	"context"
	"os"
	"sync"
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
type ExportCache struct {
	maxBytes int64

	mu       sync.Mutex
	curBytes int64
	order    *list.List // front = MRU, back = LRU
	entries  map[string]*list.Element
	hits     int64
	misses   int64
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
	}
}

// Stats returns cumulative (hits, misses) for tests and diagnostics.
func (c *ExportCache) Stats() (hits, misses int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hits, c.misses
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
