package retention

// Repro for: the GC local commits store (<fsPrefix>/gc.db, a badger DB; "./gc.db" from the
// server) is never closed or deleted.
//
// Root cause (v1.88.0) pkg/graveler/retention/active_commits.go:42-50: NewCommitsMap takes a
// cleanup func but never assigns it to CommitsMap.Cleanup, so CommitsMap.Close()
// (active_commits.go:103-107) is a no-op and the cleanupStore closure built at
// active_commits.go:151-157 (store.Close + os.RemoveAll) is never run.
//
// Run: go test ./pkg/graveler/retention/ -run 'TestReproGCStore' -count=1 -v

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dgraph-io/badger/v4"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/graveler/testutil"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/kv/kvparams"
	"github.com/treeverse/lakefs/pkg/kv/local"
)

type reproOneCommitGetter struct{ rec *graveler.CommitRecord }

func (g reproOneCommitGetter) List(context.Context) (graveler.CommitIterator, error) {
	return testutil.NewFakeCommitIterator([]*graveler.CommitRecord{g.rec}), nil
}

func (g reproOneCommitGetter) Get(_ context.Context, id graveler.CommitID) (*graveler.Commit, error) {
	if id == g.rec.CommitID {
		return g.rec.Commit, nil
	}
	return nil, graveler.ErrNotFound
}

func reproCommit() *graveler.CommitRecord {
	return &graveler.CommitRecord{
		CommitID: "c1",
		Commit:   &graveler.Commit{Version: graveler.CurrentCommitVersion, CreationDate: time.Now(), MetaRangeID: "mr1"},
	}
}

// Unit: Close() must run the cleanup passed to NewCommitsMap (its doc comment says
// "calls cleanup when closed").
func TestReproGCStore_CommitsMapCloseRunsCleanup(t *testing.T) {
	store, err := kv.Open(t.Context(), kvparams.Config{Type: local.DriverName, Local: &kvparams.Local{Path: filepath.Join(t.TempDir(), "gc.db")}})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	called := false
	cm, err := NewCommitsMap(t.Context(), reproOneCommitGetter{reproCommit()}, store, func() { called = true })
	if err != nil {
		t.Fatal(err)
	}
	cm.Close()
	if !called {
		t.Fatal("BUG: CommitsMap.Close() did not call the cleanup passed to NewCommitsMap (Cleanup field never set)")
	}
}

// End-to-end: after a complete GC-commits run (iterator fully drained) the on-disk store must be
// gone and its directory lock released.
func TestReproGCStore_RemovedAndUnlockedAfterRun(t *testing.T) {
	dir := t.TempDir()
	storePath := filepath.Join(dir, "gc.db")
	rec := reproCommit()
	sp := NewGCStartingPointIterator(testutil.NewFakeCommitIterator(nil),
		testutil.NewFakeBranchIterator([]*graveler.BranchRecord{{BranchID: "main", Branch: &graveler.Branch{CommitID: rec.CommitID}}}))
	defer sp.Close()

	seq, err := GetGarbageCollectionCommits(t.Context(), sp, reproOneCommitGetter{rec}, &graveler.GarbageCollectionRules{DefaultRetentionDays: 5}, dir)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, mr := range seq {
		if mr.Err != nil {
			t.Fatal(mr.Err)
		}
		n++
	}
	if n != 1 {
		t.Fatalf("expected 1 active commit, got %d", n)
	}

	if _, err := os.Stat(storePath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("BUG: GC local store %s still exists after the run (stat err=%v)", storePath, err)
	}
	// A second process (another lakeFS node or `lakefs gc` started in the same working
	// directory) opens the same path with its own badger instance; simulate that.
	db, err := badger.Open(badger.DefaultOptions(storePath).WithLogger(nil))
	if err != nil {
		t.Errorf("BUG: GC local store %s is still open/locked after the run: %v", storePath, err)
	} else {
		_ = db.Close()
	}
}
