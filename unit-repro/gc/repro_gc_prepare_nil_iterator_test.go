package retention

// Repro for: a failed commit lookup during GC "prepare commits" returns (nil, nil) from
// GetGarbageCollectionCommits, and SaveGarbageCollectionCommits then ranges over the nil
// iterator inside a goroutine it spawned. That goroutine has no recover(), so the whole
// process dies (exit code 2), not just the request.
//
// Root cause (v1.88.0) pkg/graveler/retention/active_commits.go:263-264:
//     if traceErr != nil { return nil, err }   // err is the outer, still-nil variable
// Fixed by e86d14569 "Fix prepare GC commits crash when fetching a parent commit fails (#10590)".
//
// Run: go test ./pkg/graveler/retention/ -run 'TestReproGCPrepare' -count=1 -v

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"regexp"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/treeverse/lakefs/pkg/block/mem"
	"github.com/treeverse/lakefs/pkg/graveler"
	"github.com/treeverse/lakefs/pkg/graveler/mock"
	"github.com/treeverse/lakefs/pkg/graveler/testutil"
)

var errReproDBUnreachable = errors.New("db unreachable")

// reproFailingCommitGetter lists no commits (as if the listing came back empty/partial) and
// fails every single-commit lookup (as if the database were unreachable).
type reproFailingCommitGetter struct{}

func (reproFailingCommitGetter) List(context.Context) (graveler.CommitIterator, error) {
	return testutil.NewFakeCommitIterator(nil), nil
}

func (reproFailingCommitGetter) Get(context.Context, graveler.CommitID) (*graveler.Commit, error) {
	return nil, errReproDBUnreachable
}

// Direct check of the function contract: on a failed lookup it must return an error, never
// (nil iterator, nil error). Fails cleanly (no panic) on v1.88.0.
func TestReproGCPrepare_FailedLookupReturnsError(t *testing.T) {
	branches := testutil.NewFakeBranchIterator([]*graveler.BranchRecord{
		{BranchID: "main", Branch: &graveler.Branch{CommitID: "c1"}},
	})
	sp := NewGCStartingPointIterator(testutil.NewFakeCommitIterator(nil), branches)
	defer sp.Close()

	seq, err := GetGarbageCollectionCommits(t.Context(), sp, reproFailingCommitGetter{},
		&graveler.GarbageCollectionRules{DefaultRetentionDays: 5}, t.TempDir())
	if err == nil {
		t.Fatalf("BUG: GetGarbageCollectionCommits returned nil error with iterator nil=%v after a failed commit lookup", seq == nil)
	}
	if !errors.Is(err, errReproDBUnreachable) {
		t.Fatalf("expected the lookup error to be returned, got %v", err)
	}
}

const reproCrashChildEnv = "LAKEFS_REPRO_GC_PREPARE_CRASH_CHILD"

// End-to-end through SaveGarbageCollectionCommits (the code behind
// POST /repositories/{repo}/gc/prepare_commits). Because the panic happens in a spawned
// goroutine it would abort the whole test binary, so the scenario runs in a child process and
// this test reports the child's death as a normal failure.
func TestReproGCPrepare_SaveCommitsDoesNotCrashProcess(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "-test.run=^TestReproGCPrepareCrashChild$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), reproCrashChildEnv+"=1")
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		panicLine := regexp.MustCompile(`(?m)^panic: .*$`).Find(out)
		frame := regexp.MustCompile(`(?m)^\S*SaveGarbageCollectionCommits\S*$`).Find(out)
		t.Fatalf("BUG: GC prepare with a failing commit lookup killed the process (%v)\n  %s\n  in goroutine: %s\n--- child output ---\n%s",
			runErr, panicLine, frame, out)
	}
}

func TestReproGCPrepareCrashChild(t *testing.T) {
	if os.Getenv(reproCrashChildEnv) == "" {
		t.Skip("helper for TestReproGCPrepare_SaveCommitsDoesNotCrashProcess")
	}
	t.Chdir(t.TempDir()) // SaveGarbageCollectionCommits hard-codes "./gc.db"

	ctrl := gomock.NewController(t)
	rm := mock.NewMockRefManager(ctrl)
	repo := &graveler.RepositoryRecord{RepositoryID: "r", Repository: &graveler.Repository{StorageNamespace: "mem://x"}}
	rm.EXPECT().ListCommits(gomock.Any(), repo).Return(testutil.NewFakeCommitIterator(nil), nil)
	rm.EXPECT().GCBranchIterator(gomock.Any(), repo).Return(testutil.NewFakeBranchIterator([]*graveler.BranchRecord{
		{BranchID: "main", Branch: &graveler.Branch{CommitID: "c1"}},
	}), nil)
	rm.EXPECT().GCCommitIterator(gomock.Any(), repo).Return(testutil.NewFakeCommitIterator(nil), nil)
	rm.EXPECT().GetCommit(gomock.Any(), repo, graveler.CommitID("c1")).Return(nil, errReproDBUnreachable)

	m := NewGarbageCollectionManager(mem.New(t.Context()), rm, "p")
	id, err := m.SaveGarbageCollectionCommits(t.Context(), repo, &graveler.GarbageCollectionRules{DefaultRetentionDays: 5})
	if err == nil {
		t.Fatalf("expected an error from a failed commit lookup, got id=%q and no error", id)
	}
	t.Logf("got expected error: %v", err)
}
