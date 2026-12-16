package graveler_test

// Deterministic repro: an acknowledged (staged, uncommitted) write reads as
// missing while a commit runs on the same branch.
//
// Interleaving (pkg/graveler/graveler.go, v1.88.0):
//  1. Reader: Graveler.Get / Graveler.List dereferences the branch once and
//     keeps {CommitID: C0, StagingToken: X, SealedTokens: []}.
//  2. Writer-side commit: Commit seals X, builds C1 (which contains the key),
//     updates the branch to {C1, Y, []} and then calls dropTokens(X) ->
//     StagingManager.DropAsync(X). The async cleaner deletes every entry of X.
//  3. Reader resumes on its stale snapshot: staging token X is now empty and
//     C0 never contained the key -> ErrNotFound / key omitted from listing.
//
// The test uses a full catalog (real Graveler, real ref/staging/committed
// managers) over the in-memory KV store and mem block adapter. A thin
// wrapper around the StagingManager pauses the reader right after it has
// taken its branch snapshot (at its first staging read), lets the commit and
// the async token drop complete, then resumes the reader.

import (
	"context"
	"errors"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/treeverse/lakefs/pkg/api/apiutil"
	"github.com/treeverse/lakefs/pkg/block"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
	"github.com/treeverse/lakefs/pkg/kv/mem"
	"github.com/treeverse/lakefs/pkg/upload"
)

// pausingStaging wraps the real StagingManager. When armed, the first Get or
// List call (made by the reader after it dereferenced the branch) signals
// `paused` and blocks until `resume` is closed.
type pausingStaging struct {
	graveler.StagingManager
	mu    sync.Mutex
	armed bool
	// suppressDrop turns DropAsync into a no-op (control experiment)
	suppressDrop bool
	paused       chan struct{}
	resume       chan struct{}
}

func (p *pausingStaging) arm() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.armed = true
	p.paused = make(chan struct{})
	p.resume = make(chan struct{})
}

func (p *pausingStaging) maybePause() {
	p.mu.Lock()
	if !p.armed {
		p.mu.Unlock()
		return
	}
	p.armed = false
	paused, resume := p.paused, p.resume
	p.mu.Unlock()
	close(paused)
	<-resume
}

func (p *pausingStaging) Get(ctx context.Context, st graveler.StagingToken, key graveler.Key) (*graveler.Value, error) {
	p.maybePause()
	return p.StagingManager.Get(ctx, st, key)
}

func (p *pausingStaging) DropAsync(ctx context.Context, st graveler.StagingToken) error {
	if p.suppressDrop {
		return nil
	}
	return p.StagingManager.DropAsync(ctx, st)
}

func (p *pausingStaging) List(ctx context.Context, st graveler.StagingToken, batchSize int) graveler.ValueIterator {
	p.maybePause()
	return p.StagingManager.List(ctx, st, batchSize)
}

const (
	rmRepo   = "repo"
	rmBranch = "main"
)

func setupReadMissCatalog(t *testing.T) (*catalog.Catalog, *graveler.Graveler, *pausingStaging) {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	viper.Set(config.BlockstoreTypeKey, block.BlockstoreTypeMem)
	viper.Set("database.type", mem.DriverName)
	cfg := &config.ConfigImpl{}
	if _, err := config.NewConfig("", cfg); err != nil {
		t.Fatalf("config: %s", err)
	}
	cfg.Committed.LocalCache.Dir = path.Join(t.TempDir(), "cache")
	c, err := catalog.New(ctx, catalog.Config{
		Config:       cfg,
		KVStore:      kvtest.GetStore(ctx, t),
		PathProvider: upload.DefaultPathProvider,
	})
	if err != nil {
		t.Fatalf("catalog: %s", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	g := c.Store.(*graveler.Graveler)
	ps := &pausingStaging{StagingManager: g.StagingManager}
	g.StagingManager = ps

	if _, err := c.CreateRepository(ctx, rmRepo, "", "mem://bucket/repo", rmBranch, false); err != nil {
		t.Fatalf("create repo: %s", err)
	}
	// a first committed object so the branch head C0 is a normal commit
	if err := c.CreateEntry(ctx, rmRepo, rmBranch, catalog.DBEntry{Path: "seed", PhysicalAddress: "seed", Checksum: "seed", Size: 1}); err != nil {
		t.Fatalf("seed: %s", err)
	}
	if _, err := c.Commit(ctx, rmRepo, rmBranch, "seed", "tester", nil, nil, nil, false); err != nil {
		t.Fatalf("seed commit: %s", err)
	}
	return c, g, ps
}

// writeAckedAndPause writes key, returns after the write is acknowledged, starts
// `read` in a goroutine with the staging pause armed, waits until the reader
// holds its branch snapshot, then commits the branch and waits for the async
// drop of the sealed token to finish. It then resumes the reader, waits for it,
// and checks the key is readable once the commit is done.
func writeAckedAndPause(t *testing.T, c *catalog.Catalog, g *graveler.Graveler, ps *pausingStaging, key string, read func()) {
	t.Helper()
	ctx := t.Context()
	if err := c.CreateEntry(ctx, rmRepo, rmBranch, catalog.DBEntry{Path: key, PhysicalAddress: key, Checksum: "c-" + key, Size: 1}); err != nil {
		t.Fatalf("write %s: %s", key, err)
	}
	// write is acknowledged; record the staging token holding it
	repo, err := g.GetRepository(ctx, rmRepo)
	if err != nil {
		t.Fatal(err)
	}
	br, err := g.GetBranch(ctx, repo, rmBranch)
	if err != nil {
		t.Fatal(err)
	}
	stagingToken := br.StagingToken

	ps.arm()
	done := make(chan struct{})
	go func() { defer close(done); read() }()
	<-ps.paused // reader has dereferenced the branch (C0, X, [])

	if _, err := c.Commit(ctx, rmRepo, rmBranch, "concurrent commit", "tester", nil, nil, nil, false); err != nil {
		t.Fatalf("commit: %s", err)
	}
	// wait for the background cleaner to drop the sealed token X
	deadline := time.Now().Add(10 * time.Second)
	for !ps.suppressDrop {
		_, err := ps.StagingManager.Get(ctx, stagingToken, graveler.Key(key))
		if errors.Is(err, graveler.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("staging token %s not dropped in time (err=%v)", stagingToken, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(ps.resume)
	<-done

	// sanity: after the commit the key is readable (no data loss)
	if _, err := c.GetEntry(ctx, rmRepo, rmBranch, key, catalog.GetEntryParams{}); err != nil {
		t.Fatalf("after commit, %s not readable: %s", key, err)
	}
}

func TestReproReadMissDuringCommit_Get(t *testing.T) {
	c, g, ps := setupReadMissCatalog(t)
	const key = "u/acked-object"
	var readErr error
	writeAckedAndPause(t, c, g, ps, key, func() {
		_, readErr = c.GetEntry(t.Context(), rmRepo, rmBranch, key, catalog.GetEntryParams{})
	})
	if readErr != nil {
		t.Fatalf("acknowledged write %q not readable on branch %q during concurrent commit: %v", key, rmBranch, readErr)
	}
}

func TestReproReadMissDuringCommit_List(t *testing.T) {
	c, g, ps := setupReadMissCatalog(t)
	const key = "u/acked-object"
	var (
		entries []*catalog.DBEntry
		listErr error
	)
	writeAckedAndPause(t, c, g, ps, key, func() {
		entries, _, listErr = c.ListEntries(t.Context(), rmRepo, rmBranch, "u/", "", "", 100)
	})
	if listErr != nil {
		t.Fatalf("list: %s", listErr)
	}
	for _, e := range entries {
		if e.Path == key {
			return
		}
	}
	t.Fatalf("acknowledged write %q omitted from listing of branch %q during concurrent commit (got %d entries)", key, rmBranch, len(entries))
}

// Control: identical interleaving, but the commit's drop of the sealed token is
// suppressed. The stale reader then finds the key in sealed token X and the
// read succeeds, showing the miss is caused by the drop of the token the
// reader's snapshot still references. Passes on every version.
func TestReproReadMissDuringCommit_ControlNoDrop(t *testing.T) {
	c, g, ps := setupReadMissCatalog(t)
	ps.suppressDrop = true
	const key = "u/acked-object"
	var readErr error
	writeAckedAndPause(t, c, g, ps, key, func() {
		_, readErr = c.GetEntry(t.Context(), rmRepo, rmBranch, key, catalog.GetEntryParams{})
	})
	if readErr != nil {
		t.Fatalf("control: read failed even without token drop: %v", readErr)
	}
}

// pausingCommitted blocks CommittedManager.Commit (called by Graveler.Commit
// after the branch was sealed to {C0, Y, [X]} and before the branch moves to
// C1) until `release` is closed.
type pausingCommitted struct {
	graveler.CommittedManager
	entered chan struct{}
	release chan struct{}
}

func (p *pausingCommitted) Commit(ctx context.Context, storageID graveler.StorageID, ns graveler.StorageNamespace, base graveler.MetaRangeID, changes graveler.ValueIterator, allowEmpty bool, opts ...graveler.SetOptionsFunc) (graveler.MetaRangeID, graveler.DiffSummary, error) {
	close(p.entered)
	<-p.release
	return p.CommittedManager.Commit(ctx, storageID, ns, base, changes, allowEmpty, opts...)
}

// Consequence of the same stale snapshot on the write path: a conditional
// create (If-None-Match: *, as built by the API and S3 gateway) runs while a
// commit is in flight. Graveler.handleUpdate (graveler.go) calls g.Get to find
// the current value; that Get misses the existing acknowledged key, the
// condition passes, and the write lands on the live staging token Y, so
// safeBranchWrite's token re-check does not retry. The create succeeds and
// silently overwrites the existing object.
//
// Interleaving: key K acked on token X; commit seals branch to {C0, Y, [X]}
// and is paused before building C1; the conditional put dereferences
// {C0, Y, [X]} and is paused at its first staging read; the commit completes
// and X is dropped; the conditional put resumes.
func TestReproReadMissDuringCommit_IfNoneMatchOverwrites(t *testing.T) {
	c, g, ps := setupReadMissCatalog(t)
	ctx := t.Context()
	const key = "u/create-once"
	if err := c.CreateEntry(ctx, rmRepo, rmBranch, catalog.DBEntry{Path: key, PhysicalAddress: "first", Checksum: "first", Size: 1}); err != nil {
		t.Fatalf("first write: %s", err)
	}
	repo, err := g.GetRepository(ctx, rmRepo)
	if err != nil {
		t.Fatal(err)
	}
	br, err := g.GetBranch(ctx, repo, rmBranch)
	if err != nil {
		t.Fatal(err)
	}
	tokenX := br.StagingToken

	pc := &pausingCommitted{CommittedManager: g.CommittedManager, entered: make(chan struct{}), release: make(chan struct{})}
	g.CommittedManager = pc
	commitDone := make(chan error, 1)
	go func() {
		_, err := c.Commit(ctx, rmRepo, rmBranch, "concurrent commit", "tester", nil, nil, nil, false)
		commitDone <- err
	}()
	<-pc.entered // branch is now {C0, Y, [X]}

	ifNoneMatch := "*"
	cond, err := apiutil.BuildConditionFromParams(nil, &ifNoneMatch)
	if err != nil {
		t.Fatal(err)
	}
	ps.arm()
	putDone := make(chan error, 1)
	go func() {
		putDone <- c.CreateEntry(ctx, rmRepo, rmBranch,
			catalog.DBEntry{Path: key, PhysicalAddress: "second", Checksum: "second", Size: 2},
			graveler.WithCondition(*cond))
	}()
	<-ps.paused // conditional put holds snapshot {C0, Y, [X]}

	close(pc.release)
	if err := <-commitDone; err != nil {
		t.Fatalf("commit: %s", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := ps.StagingManager.Get(ctx, tokenX, graveler.Key(key))
		if errors.Is(err, graveler.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("staging token %s not dropped in time (err=%v)", tokenX, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(ps.resume)
	putErr := <-putDone

	ent, getErr := c.GetEntry(ctx, rmRepo, rmBranch, key, catalog.GetEntryParams{})
	if getErr != nil {
		t.Fatalf("get after: %s", getErr)
	}
	if !errors.Is(putErr, graveler.ErrPreconditionFailed) {
		t.Fatalf("If-None-Match:* create of existing key %q returned %v (want ErrPreconditionFailed); object now has physical address %q (was \"first\")",
			key, putErr, ent.PhysicalAddress)
	}
}
