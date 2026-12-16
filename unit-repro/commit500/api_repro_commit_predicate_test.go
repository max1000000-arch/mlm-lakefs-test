package api_test

// Repro (Antithesis bughunt): concurrent commits on one branch over the real
// in-memory stack (mem KV, real graveler/ref manager, real HTTP handler).
// Some commits lose the CAS race while sealing the staging token and the
// client receives HTTP 500 "predicate failed".
//
// Asserts CORRECT behaviour (no 5xx; 201, or a retriable 409/429), so it
// FAILS on v1.88.0.

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-openapi/swag"
	"github.com/treeverse/lakefs/pkg/api/apigen"
	"github.com/treeverse/lakefs/pkg/catalog"
	"github.com/treeverse/lakefs/pkg/config"
	"github.com/treeverse/lakefs/pkg/testutil"
)

func TestReproConcurrentCommitReturns500(t *testing.T) {
	clt, deps := setupClientWithAdmin(t)
	ctx := t.Context()

	repo := testUniqueRepoName()
	_, err := deps.catalog.CreateRepository(ctx, repo, config.SingleBlockstoreID, onBlock(deps, repo), "main", false)
	testutil.MustDo(t, "create repo", err)

	const (
		rounds  = 20
		writers = 8
	)
	var (
		mu           sync.Mutex
		statusCounts = map[int]int{}
		firstBad     string
		roundsHit    int
	)
	for round := 0; round < rounds; round++ {
		testutil.MustDo(t, "create entry", deps.catalog.CreateEntry(ctx, repo, "main", catalog.DBEntry{
			Path: fmt.Sprintf("r%d", round), PhysicalAddress: "pa", CreationDate: time.Now(), Size: 1, Checksum: "cs",
		}))
		hit := false
		var wg sync.WaitGroup
		start := make(chan struct{})
		for w := 0; w < writers; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				<-start
				resp, err := clt.CommitWithResponse(ctx, repo, "main", &apigen.CommitParams{}, apigen.CommitJSONRequestBody{
					Message:    fmt.Sprintf("round %d writer %d", round, w),
					AllowEmpty: swag.Bool(true),
				})
				if err != nil {
					t.Errorf("transport error: %v", err)
					return
				}
				mu.Lock()
				defer mu.Unlock()
				code := resp.StatusCode()
				statusCounts[code]++
				if code >= 500 {
					hit = true
					if firstBad == "" {
						firstBad = fmt.Sprintf("HTTP %d: %s", code, strings.TrimSpace(string(resp.Body)))
					}
				}
			}(w)
		}
		close(start)
		wg.Wait()
		if hit {
			roundsHit++
		}
	}
	t.Logf("status counts over %d commits: %v; rounds with a 5xx: %d/%d", rounds*writers, statusCounts, roundsHit, rounds)
	for code, n := range statusCounts {
		switch code {
		case http.StatusCreated, http.StatusConflict, http.StatusTooManyRequests:
		default:
			t.Errorf("concurrent commit returned unexpected status %d (%d times); first 5xx: %s", code, n, firstBad)
		}
	}
}
