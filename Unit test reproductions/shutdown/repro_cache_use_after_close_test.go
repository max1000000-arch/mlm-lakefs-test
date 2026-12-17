package sstable_test

// Repro (consequence of the shutdown bug): after Catalog.Close() a request
// handler that is still running and opens a range (any committed read:
// get/list/diff/commit/merge) hits a freed Pebble block cache.
//
// Real lakeFS code: sstable.NewPebbleSSTableRangeManager, RangeManager.NewRangeIterator,
// RangeManager.Close, and the exact cache reference sequence used by
// catalog.New/buildCommittedManager (pkg/catalog/catalog.go:358-359,468,477):
//   cache := pebble.NewCache(size); defer cache.Unref()
//   two RangeManagers (range + metarange) each Ref() the cache
// Catalog.Close() (pkg/catalog/catalog.go:3294-3297) calls Close() on both
// managers; each Unref()s the cache (range_manager.go:183-185); when no sstable
// reader is open the count hits 0 and every cache shard is freed.
//
// NOTE: a reader that is already open at Close() time holds its own cache ref
// (pebble sstable.NewReader calls Cache.Ref()), so it is NOT harmed. The hazard
// is a handler that opens a range AFTER the close: pebble's Cache.Ref() sees
// 0->1 and panics "pebble: inconsistent reference count: 1" (the message seen
// in the Antithesis logs); the refcount is left at 1, so the next opener does
// not panic but reads the freed (nil-ptr) shard maps -> SIGSEGV.
//
// Test scaffolding: a one-file pyramid.FS, a generated sstable, and the
// ordering "catalog closed -> handler still running opens a range", which is
// what lakefs run allows when gracefulShutdown returns early (see
// cmd/lakefs/cmd/repro_graceful_shutdown_test.go). This test documents the
// mechanism; it does NOT test the run.go fix, and fails on every version.

import (
	"context"
	"crypto"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
	pebblesst "github.com/cockroachdb/pebble/sstable"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/graveler/sstable"
	"github.com/treeverse/lakefs/pkg/pyramid"
)

type oneFileFS struct{ path string }

func (f oneFileFS) Close() error { return nil }
func (f oneFileFS) Create(context.Context, string, string) (pyramid.StoredFile, error) {
	return nil, fmt.Errorf("not implemented")
}
func (f oneFileFS) Open(context.Context, string, string, string) (pyramid.File, error) {
	return os.Open(f.path)
}
func (f oneFileFS) Exists(context.Context, string, string, string) (bool, error) { return true, nil }
func (f oneFileFS) GetRemoteURI(context.Context, string) (string, error)         { return "", nil }

// newClosedCatalogRangeManager mirrors catalog.New + Catalog.Close for the sstable cache.
func newClosedCatalogRangeManager(t *testing.T) *sstable.RangeManager {
	t.Helper()
	const numKeys = 100000
	path := filepath.Join(t.TempDir(), "range.sst")
	out, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := pebblesst.NewWriter(out, pebblesst.WriterOptions{BlockSize: 256, Compression: pebblesst.SnappyCompression})
	for i := 0; i < numKeys; i++ {
		if err := w.Set([]byte(fmt.Sprintf("key-%08d", i)), []byte(fmt.Sprintf("value-%08d-padding-padding", i))); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	// catalog.New: pebble.NewCache + defer Unref, two managers sharing it.
	cache := pebble.NewCache(8 << 20)
	fs := oneFileFS{path: path}
	rangeManager := sstable.NewPebbleSSTableRangeManager(cache, fs, crypto.SHA256, config.SingleBlockstoreID)
	metaManager := sstable.NewPebbleSSTableRangeManager(cache, fs, crypto.SHA256, config.SingleBlockstoreID)
	cache.Unref() // deferred Unref at the end of catalog.New

	// A running server has a warm cache: serve one full range read first.
	if n, p := readRange(rangeManager); p != nil || n != numKeys {
		t.Fatalf("warm-up read: %d keys, panic=%v", n, p)
	}

	// Catalog.Close() closes every manager (no reader open at this instant).
	_ = rangeManager.Close()
	_ = metaManager.Close()
	return rangeManager
}

func readRange(rm *sstable.RangeManager) (n int, panicVal any) {
	defer func() { panicVal = recover() }()
	it, err := rm.NewRangeIterator(context.Background(), "ns", "range")
	if err != nil {
		panic(err)
	}
	defer it.Close()
	for it.Next() {
		n++
	}
	return n, nil
}

func TestReproRangeReadAfterCatalogClosePanics(t *testing.T) {
	// gracefulShutdown returned early -> deferred c.Close() ran; a request
	// handler that is still running now reads a range.
	rangeManager := newClosedCatalogRangeManager(t)
	if _, p := readRange(rangeManager); p != nil {
		t.Fatalf("in-flight handler panicked reading a range after Catalog.Close freed the shared Pebble cache: %v", p)
	}
}

// Second handler after the first one's panic: the refcount was left at 1, so
// Ref() no longer panics and the reader uses the freed cache shards. This
// kills the process (unrecoverable), so it runs in a child test process.
func TestReproSecondRangeReadAfterCatalogCloseCrashesProcess(t *testing.T) {
	if os.Getenv("REPRO_CHILD") == "1" {
		rangeManager := newClosedCatalogRangeManager(t)
		_, p1 := readRange(rangeManager)
		fmt.Printf("first reader: panic=%v\n", p1)
		n, p2 := readRange(rangeManager)
		fmt.Printf("second reader: read %d keys, panic=%v\n", n, p2)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestReproSecondRangeReadAfterCatalogCloseCrashesProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "REPRO_CHILD=1")
	out, err := cmd.CombinedOutput()
	lines := strings.Split(string(out), "\n")
	if len(lines) > 12 {
		lines = lines[:12]
	}
	t.Logf("child exit: %v\n%s", err, strings.Join(lines, "\n"))
	if err != nil {
		t.Fatalf("process crashed when a second handler read a range after Catalog.Close: %v", err)
	}
}
