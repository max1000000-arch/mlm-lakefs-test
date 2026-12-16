// lakeFS v1.88.0: SaveGarbageCollectionCommits panics (nil iterator, process exit) when loading a commit fails.
// Deterministic, in-process, no database needed: the commit list is empty, one branch head exists, and GetCommit fails,
// i.e. "a commit that is not in the local map, then the lookup fails".
//
// How to run: put this file in a scratch Go module whose go.mod has
//     require github.com/treeverse/lakefs v0.0.0
//     replace github.com/treeverse/lakefs => <path to a checkout of the lakeFS v1.88.0 tag>
// (plus github.com/golang/mock), then:   GOFLAGS=-mod=mod go test ./...
// Expected on v1.88.0: "panic: runtime error: invalid memory address or nil pointer dereference" in
// SaveGarbageCollectionCommits.func1, and the test binary exits FAIL. On v1.89.0 the call returns an error instead.
package scratch

import (
	"errors"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/treeverse/lakefs/pkg/block/mem"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/graveler/mock"
	"github.com/treeverse/lakefs/pkg/graveler/retention"
	"github.com/treeverse/lakefs/pkg/graveler/testutil"
)

func TestGCPrepareWithFailingCommitLookup(t *testing.T) {
	ctrl := gomock.NewController(t)
	rm := mock.NewMockRefManager(ctrl)
	repo := &graveler.RepositoryRecord{RepositoryID: "r", Repository: &graveler.Repository{StorageNamespace: "mem://x"}}
	rm.EXPECT().ListCommits(gomock.Any(), repo).Return(testutil.NewFakeCommitIterator(nil), nil)
	rm.EXPECT().GCBranchIterator(gomock.Any(), repo).Return(testutil.NewFakeBranchIterator([]*graveler.BranchRecord{{BranchID: "main", Branch: &graveler.Branch{CommitID: "c1"}}}), nil)
	rm.EXPECT().GCCommitIterator(gomock.Any(), repo).Return(testutil.NewFakeCommitIterator(nil), nil)
	rm.EXPECT().GetCommit(gomock.Any(), repo, graveler.CommitID("c1")).Return(nil, errors.New("db unreachable"))
	m := retention.NewGarbageCollectionManager(mem.New(t.Context()), rm, "p")
	id, err := m.SaveGarbageCollectionCommits(t.Context(), repo, &graveler.GarbageCollectionRules{DefaultRetentionDays: 5})
	if err == nil {
		t.Fatalf("expected an error from a failed commit lookup, got id=%q and no error", id)
	}
}
