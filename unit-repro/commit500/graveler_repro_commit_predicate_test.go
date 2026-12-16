package graveler_test

// Repro (Antithesis bughunt): a single KV compare-and-set collision while
// Commit seals the staging token leaks kv.ErrPredicateFailed to the caller.
// The API layer has no mapping for kv.ErrPredicateFailed, so the client gets
// HTTP 500 "predicate failed".
//
// The test asserts the CORRECT behaviour (the collision is retried, or at
// least surfaced as a retriable/conflict error), so it FAILS on v1.88.0.

import (
	"context"
	"errors"
	"testing"

	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/graveler/testutil"
	"github.com/treeverse/lakefs/pkg/kv"
)

// collidingRefManager behaves like RefsFake, except that the first
// BranchUpdate loses a compare-and-set race: a concurrent writer rotates the
// staging token first, so the conditional write fails with
// kv.ErrPredicateFailed. This is exactly what kv.SetMsgIf returns from
// ref.Manager.BranchUpdate when another commit wins the race.
type collidingRefManager struct {
	*testutil.RefsFake
	collisions int // remaining collisions to inject
	calls      int
}

func (m *collidingRefManager) BranchUpdate(ctx context.Context, repo *graveler.RepositoryRecord, branchID graveler.BranchID, f graveler.BranchUpdateFunc) error {
	m.calls++
	if m.collisions > 0 {
		m.collisions--
		// concurrent writer won: branch changed under us
		m.Branch.SealedTokens = append([]graveler.StagingToken{m.Branch.StagingToken}, m.Branch.SealedTokens...)
		m.Branch.StagingToken = "concurrent-writer-token"
		return kv.ErrPredicateFailed
	}
	return m.RefsFake.BranchUpdate(ctx, repo, branchID, f)
}

func TestReproCommitSealLeaksPredicateFailed(t *testing.T) {
	const (
		rangeID  = graveler.MetaRangeID("rangeID")
		commitID = graveler.CommitID("commitID")
	)
	refs := &collidingRefManager{
		RefsFake: &testutil.RefsFake{
			CommitID: commitID,
			Branch:   &graveler.Branch{CommitID: commitID, StagingToken: "st"},
			Commits:  map[graveler.CommitID]*graveler.Commit{commitID: {MetaRangeID: rangeID}},
		},
		collisions: 1, // exactly one CAS collision
	}
	g := newGraveler(t,
		&testutil.CommittedFake{MetaRangeID: rangeID},
		&testutil.StagingFake{ValueIterator: testutil.NewValueIteratorFake(nil)},
		refs, nil, testutil.NewProtectedBranchesManagerFake())
	repo := &graveler.RepositoryRecord{
		RepositoryID: "repo",
		Repository:   &graveler.Repository{StorageNamespace: "mock-sn"},
	}

	_, err := g.Commit(t.Context(), repo, "main", graveler.CommitParams{
		Committer:  "c",
		Message:    "m",
		AllowEmpty: true,
	})
	t.Logf("BranchUpdate calls: %d, Commit error: %v", refs.calls, err)

	if errors.Is(err, kv.ErrPredicateFailed) && !errors.Is(err, graveler.ErrTooManyTries) && !errors.Is(err, graveler.ErrConflictFound) {
		t.Fatalf("Commit leaked raw kv.ErrPredicateFailed after a single CAS collision (API maps this to HTTP 500): %v", err)
	}
	if err != nil {
		t.Fatalf("expected Commit to retry a single CAS collision and succeed, got: %v", err)
	}
}
