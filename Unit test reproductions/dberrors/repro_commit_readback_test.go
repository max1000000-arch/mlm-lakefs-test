package catalog_test

// Repro: Catalog.Commit / Catalog.CherryPick report graveler.ErrCommitNotFound
// (HTTP 404 via handleAPIError) for a commit that WAS created, when the read-back
// of the new commit (used only to build the response) hits a transient KV error.
// catalog.go replaces any error from that read-back with ErrCommitNotFound.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"sync"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/treeverse/lakefs/pkg/block"
	"github.com/treeverse/lakefs/pkg/cache"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/graveler/settings"
	"github.com/treeverse/lakefs/pkg/kv"
	"github.com/treeverse/lakefs/pkg/kv/kvtest"
	"github.com/treeverse/lakefs/pkg/kv/mem"
	"github.com/treeverse/lakefs/pkg/upload"
)

var errReproDBDown = fmt.Errorf("postgres get: %w", errors.New("failed to connect to `host=postgres`: dial tcp: connection refused"))

// readBackFailStore: while armed, every commit record written (SetIf on "commits/...")
// is remembered, and the FIRST Get of that same key fails with a transient DB error.
// Later Gets succeed. This models "write committed, then a connection blip on the next read".
type readBackFailStore struct {
	kv.Store
	mu      sync.Mutex
	armed   bool
	pending map[string]bool
	failed  []string
}

func (s *readBackFailStore) arm(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = on
	s.pending = map[string]bool{}
	s.failed = nil
}

func (s *readBackFailStore) SetIf(ctx context.Context, pk, key, value []byte, pred kv.Predicate) error {
	err := s.Store.SetIf(ctx, pk, key, value, pred)
	s.mu.Lock()
	if err == nil && s.armed && bytes.HasPrefix(key, []byte("commits/")) {
		s.pending[string(pk)+"|"+string(key)] = true
	}
	s.mu.Unlock()
	return err
}

func (s *readBackFailStore) Get(ctx context.Context, pk, key []byte) (*kv.ValueWithPredicate, error) {
	s.mu.Lock()
	k := string(pk) + "|" + string(key)
	if s.armed && s.pending[k] {
		delete(s.pending, k)
		s.failed = append(s.failed, string(key))
		s.mu.Unlock()
		return nil, errReproDBDown
	}
	s.mu.Unlock()
	return s.Store.Get(ctx, pk, key)
}

func newReproCatalog(t *testing.T) (*catalog.Catalog, *readBackFailStore) {
	t.Helper()
	ctx := t.Context()
	viper.Set(config.BlockstoreTypeKey, block.BlockstoreTypeMem)
	viper.Set("database.type", mem.DriverName)
	cfg := &config.ConfigImpl{}
	if _, err := config.NewConfig("", cfg); err != nil {
		t.Fatal("config:", err)
	}
	cfg.Committed.LocalCache.Dir = path.Join(t.TempDir(), "cache")
	store := &readBackFailStore{Store: kvtest.GetStore(ctx, t), pending: map[string]bool{}}
	c, err := catalog.New(context.WithoutCancel(ctx), catalog.Config{
		Config:                cfg,
		KVStore:               store,
		SettingsManagerOption: settings.WithCache(cache.NoCache),
		PathProvider:          upload.DefaultPathProvider,
	})
	if err != nil {
		t.Fatal("catalog:", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c, store
}

func reproPut(t *testing.T, c *catalog.Catalog, repo, branch, p string) {
	t.Helper()
	err := c.CreateEntry(t.Context(), repo, branch, catalog.DBEntry{
		Path: p, PhysicalAddress: "mem://addr/" + p, CreationDate: time.Now(), Size: 1, Checksum: "x",
	})
	if err != nil {
		t.Fatal("create entry:", err)
	}
}

func TestReproCommitReadBackErrorIsNotCommitNotFound(t *testing.T) {
	ctx := t.Context()
	c, store := newReproCatalog(t)
	const repo = "repo1"
	if _, err := c.CreateRepository(ctx, repo, "", "mem://repo1", "main", false); err != nil {
		t.Fatal("create repo:", err)
	}
	if _, err := c.CreateBranch(ctx, repo, "feature", "main"); err != nil {
		t.Fatal("create branch:", err)
	}

	t.Run("commit", func(t *testing.T) {
		reproPut(t, c, repo, "main", "a.txt")
		store.arm(true)
		log, err := c.Commit(ctx, repo, "main", "msg-commit", "tester", nil, nil, nil, false)
		failed := store.failed
		store.arm(false)
		if len(failed) == 0 {
			t.Fatal("injection did not trigger (no read-back of the new commit)")
		}
		t.Logf("injected transient error on read-back of %v; Commit returned err=%v", failed, err)

		// The commit was applied: branch head now has it, and it is readable.
		head, gerr := c.GetBranchReference(ctx, repo, "main")
		if gerr != nil {
			t.Fatal("get branch:", gerr)
		}
		if _, gerr := c.GetCommit(ctx, repo, head); gerr != nil {
			t.Fatal("get new commit:", gerr)
		}
		if log != nil && log.Reference != head {
			t.Fatalf("returned ref %s != branch head %s", log.Reference, head)
		}
		t.Logf("branch main head after 'failed' commit = %s (commit exists)", head)

		if errors.Is(err, graveler.ErrCommitNotFound) || errors.Is(err, graveler.ErrNotFound) {
			t.Errorf("Commit was applied (head=%s) but caller got %q, which the API maps to HTTP 404", head, err)
		}
	})

	t.Run("cherry-pick", func(t *testing.T) {
		reproPut(t, c, repo, "feature", "b.txt")
		src, err := c.Commit(ctx, repo, "feature", "msg-feature", "tester", nil, nil, nil, false)
		if err != nil {
			t.Fatal("source commit:", err)
		}
		before, _ := c.GetBranchReference(ctx, repo, "main")

		store.arm(true)
		_, err = c.CherryPick(ctx, repo, "main", catalog.CherryPickParams{Reference: src.Reference, Committer: "tester"})
		failed := store.failed
		store.arm(false)
		if len(failed) == 0 {
			t.Fatal("injection did not trigger (no read-back of the new commit)")
		}
		t.Logf("injected transient error on read-back of %v; CherryPick returned err=%v", failed, err)

		after, gerr := c.GetBranchReference(ctx, repo, "main")
		if gerr != nil {
			t.Fatal("get branch:", gerr)
		}
		if after == before {
			t.Fatal("cherry-pick was not applied; injection hit before the write")
		}
		newCommit, gerr := c.GetCommit(ctx, repo, after)
		if gerr != nil {
			t.Fatal("get cherry-picked commit:", gerr)
		}
		t.Logf("branch main moved %s -> %s (parent %v): cherry-pick applied", before, after, newCommit.Parents)

		if errors.Is(err, graveler.ErrCommitNotFound) || errors.Is(err, graveler.ErrNotFound) {
			t.Errorf("CherryPick was applied (main %s -> %s) but caller got %q, which the API maps to HTTP 404", before, after, err)
		}

		// Claimed consequence: a client retrying after the 404 applies the cherry-pick twice.
		// Informational only (not asserted): show what a retry actually does.
		_, rerr := c.CherryPick(ctx, repo, "main", catalog.CherryPickParams{Reference: src.Reference, Committer: "tester"})
		again, _ := c.GetBranchReference(ctx, repo, "main")
		t.Logf("retry of the same cherry-pick: err=%v, main head %s -> %s (duplicate commit created: %v)", rerr, after, again, again != after)
		if again != after {
			dup, _ := c.GetCommit(ctx, repo, again)
			t.Logf("duplicate commit %q metarange=%s, first cherry-pick metarange=%s (same content: %v)",
				dup.Message, dup.MetaRangeID, newCommit.MetaRangeID, dup.MetaRangeID == newCommit.MetaRangeID)
		}
	})
}
