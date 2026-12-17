package main

// Round 3 rules: tags, revert and cherry-pick, branch delete and recreate, GC rules and retention, import.
// Every rule answers "did the system keep its promise?" only from responses that actually came back (HTTP status below 500,
// no transport error). An ambiguous outcome (timeout, 5xx under faults) ends the rule without asserting.

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"hegel.dev/go/hegel"
)

const importDir = "/data/import" // shared volume: the driver writes source files, the lakeFS nodes read them

func (r resp) clear() bool { return r.err == nil && r.code < 500 } // a definite answer

func md5map(m map[string][]byte) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = md5hex(v)
	}
	return out
}

func copyModel(m map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ---------------------------------------------------------------- tags

func (m *machine) getTag(node int, name string) (code int, commit string, ok bool) {
	r := m.c.do(node, "GET", "/repositories/"+m.repo+"/tags/"+ref(name), nil, nil, "")
	if !r.clear() {
		return 0, "", false
	}
	return r.code, jsonField(r.body, "commit_id"), true
}

func (m *machine) createTag(node int, name, commit string, force bool) resp {
	return m.c.json(node, "POST", "/repositories/"+m.repo+"/tags", map[string]any{"id": name, "ref": commit, "force": force})
}

// RuleTag: a tag always resolves to the commit it was created on, is never moved by a rejected create, disappears when
// deleted, and a recreated tag points at the new commit, never the old one.
func (m *machine) RuleTag(tc hegel.TestCase) {
	m.mu.Lock()
	if len(m.order) < 2 {
		m.mu.Unlock()
		return
	}
	id := m.order[hegel.Draw(tc, hegel.Integers(0, len(m.order)-1))]
	other := m.order[hegel.Draw(tc, hegel.Integers(0, len(m.order)-1))]
	keep := hegel.Draw(tc, hegel.Booleans())
	m.mu.Unlock()
	name := fmt.Sprintf("t%d", m.seq.Add(1))
	node := m.node(tc)
	cr := seen("tag-create", m.createTag(node, name, id, false))
	if cr.code != 201 || cr.err != nil {
		return
	}
	assert.Always(jsonField(cr.body, "commit_id") == id, "a new tag points at the commit it was created on",
		map[string]any{"tag": name, "want": id, "body": string(cr.body)})
	for n := range m.c.urls {
		if code, got, ok := m.getTag(n, name); ok {
			assert.Always(code == 200 && got == id, "a tag resolves to the same commit from every node",
				map[string]any{"tag": name, "node": n, "want": id, "got": got, "status": code})
		}
	}
	// reading through the tag equals reading the commit
	lt, e1 := m.c.listAPI(m.node(tc), m.repo, name, "")
	lc, e2 := m.c.listAPI(m.node(tc), m.repo, id, "")
	if e1 == nil && e2 == nil {
		assert.Always(sameMap(lt, lc), "reading through a tag shows exactly the tagged commit's contents",
			map[string]any{"tag": name, "commit": id, "tag_count": len(lt), "commit_count": len(lc)})
	}
	if other != id {
		// a create over an existing tag is rejected, and never moves the tag
		r2 := m.createTag(m.node(tc), name, other, false)
		if r2.clear() {
			assert.Always(r2.code == 409, "creating a tag that already exists is rejected with a conflict",
				map[string]any{"tag": name, "status": r2.code, "body": string(r2.body)})
		}
		if code, got, ok := m.getTag(m.node(tc), name); ok && r2.clear() {
			assert.Always(code == 200 && got == id, "a rejected tag create never moves the tag",
				map[string]any{"tag": name, "want": id, "got": got, "status": code})
		}
	}
	if keep {
		m.mu.Lock()
		m.tags[name] = id
		m.mu.Unlock()
		assert.Sometimes(true, "a long-lived tag is registered", nil)
		return
	}
	dr := m.c.do(m.node(tc), "DELETE", "/repositories/"+m.repo+"/tags/"+ref(name), nil, nil, "")
	if !dr.ok() {
		return
	}
	for n := range m.c.urls {
		if code, _, ok := m.getTag(n, name); ok {
			assert.Always(code == 404, "a deleted tag no longer resolves, on any node", map[string]any{"tag": name, "node": n, "status": code})
		}
	}
	if other == id {
		return
	}
	rr := m.createTag(m.node(tc), name, other, false)
	if rr.code != 201 {
		return
	}
	for n := range m.c.urls {
		if code, got, ok := m.getTag(n, name); ok {
			assert.Always(code == 200 && got == other, "a tag recreated after deletion points at the new commit, never the old one",
				map[string]any{"tag": name, "node": n, "old": id, "new": other, "got": got, "status": code})
		}
	}
	m.c.do(m.node(tc), "DELETE", "/repositories/"+m.repo+"/tags/"+ref(name), nil, nil, "")
	assert.Sometimes(true, "a tag is deleted and recreated on another commit", nil)
}

// RuleCheckTag: a long-lived tag keeps resolving to the commit it was created on, whatever else happens.
func (m *machine) RuleCheckTag(tc hegel.TestCase) {
	m.mu.Lock()
	var names []string
	for n := range m.tags {
		names = append(names, n)
		if len(names) >= 30 {
			break
		}
	}
	if len(names) == 0 {
		m.mu.Unlock()
		return
	}
	name := names[hegel.Draw(tc, hegel.Integers(0, len(names)-1))]
	want := m.tags[name]
	m.mu.Unlock()
	if code, got, ok := m.getTag(m.node(tc), name); ok {
		assert.Always(code == 200 && got == want, "a long-lived tag always resolves to the commit it was created on",
			map[string]any{"tag": name, "want": want, "got": got, "status": code})
	}
}

// ---------------------------------------------------------------- revert and cherry-pick

// checkRes is the outcome of comparing a branch's committed view with an exact model. The caller asserts with a literal
// message, so every property keeps a stable name.
type checkRes struct {
	haveList, listOK, haveRead, readOK bool
	det, rdet                          map[string]any
}

func (m *machine) checkBranch(tc hegel.TestCase, br string, want map[string][]byte, extra map[string]any) (r checkRes) {
	l, err := m.c.listAPI(m.node(tc), m.repo, br+"@", "")
	if err != nil {
		return
	}
	r.haveList, r.listOK = true, sameMap(l, md5map(want))
	r.det = map[string]any{"branch": br, "want": keysOf(md5map(want)), "got": keysOf(l)}
	for k, v := range extra {
		r.det[k] = v
	}
	for k, d := range want { // one object's bytes, through the API (the gateway has no committed-view ref)
		if got, found, ok := m.read(m.node(tc), false, br+"@", k); ok {
			r.haveRead, r.readOK = true, found && string(got) == string(d)
			r.rdet = map[string]any{"branch": br, "path": k, "found": found}
		}
		break
	}
	return
}

// parentOf reports whether the head of br has exactly one parent, want.
func (m *machine) parentOf(tc hegel.TestCase, br, want string) (have, ok bool, det map[string]any) {
	h, err := m.c.headID(m.node(tc), m.repo, br)
	if err != nil || h == "" {
		return
	}
	cr := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/commits/"+h, nil, nil, "")
	if !cr.ok() {
		return
	}
	ps := parents(cr.body)
	return true, len(ps) == 1 && fmt.Sprint(ps[0]) == want, map[string]any{"branch": br, "head": h, "want_parent": want, "parents": ps}
}

// RuleRevertCherryPick: exact models of revert and cherry-pick on private branches.
//
//	C1: k0..kn-1     C2: k0 overwritten, k1 deleted, kN added     C3: w added (unrelated)
//	revert C2 on the branch at C3     -> C1's keys plus w
//	cherry-pick C2 onto a branch at C1 -> C2's keys
//	cherry-pick C2 onto a branch at C1 plus an unrelated key z -> C2's keys plus z
//	cherry-pick C2 onto a branch whose k0 changed differently  -> conflict, nothing applied
func (m *machine) RuleRevertCherryPick(tc hegel.TestCase) {
	seq := m.seq.Add(1)
	p := fmt.Sprintf("v%d", seq)
	node := m.node(tc)
	if !seen("create-branch", m.c.createBranch(node, m.repo, p, m.base)).ok() {
		return
	}
	var cleanup []string
	cleanup = append(cleanup, p)
	defer func() {
		for _, b := range cleanup {
			m.c.deleteBranch(m.node(tc), m.repo, b)
		}
	}()
	put := func(br, path string, data []byte) bool {
		if hegel.Draw(tc, hegel.Booleans()) {
			return m.c.putS3(m.node(tc), m.repo, br, path, data) == nil
		}
		return seen("put", m.c.putAPI(m.node(tc), m.repo, br, path, data)).ok()
	}
	commit := func(br string) (string, bool) {
		r := seen("commit", m.c.commit(m.node(tc), m.repo, br))
		if r.code != 201 {
			return "", false
		}
		return jsonField(r.body, "id"), true
	}
	key := func(i int) string { return fmt.Sprintf("v/%d/k%d", seq, i) }
	n := hegel.Draw(tc, hegel.Integers(2, 5))
	s1 := map[string][]byte{}
	for i := 0; i < n; i++ {
		d := mkval(p, key(i), seq, hegel.Draw(tc, hegel.SampledFrom([]int{0, 40, 2000})))
		if !put(p, key(i), d) {
			return
		}
		s1[key(i)] = d
	}
	c1, ok := commit(p)
	if !ok {
		return
	}
	// C2
	s2 := copyModel(s1)
	d0 := mkval(p, key(0), seq+7000000, 61)
	if !put(p, key(0), d0) {
		return
	}
	s2[key(0)] = d0
	if !seen("delete", m.c.delAPI(m.node(tc), m.repo, p, key(1))).ok() {
		return
	}
	delete(s2, key(1))
	dn := mkval(p, key(n), seq, 33)
	if !put(p, key(n), dn) {
		return
	}
	s2[key(n)] = dn
	c2, ok := commit(p)
	if !ok {
		return
	}
	// C3: an unrelated key
	wk := fmt.Sprintf("v/%d/w", seq)
	dw := mkval(p, wk, seq, 25)
	if !put(p, wk, dw) {
		return
	}
	if _, ok := commit(p); !ok {
		return
	}
	head3, err := m.c.headID(m.node(tc), m.repo, p)
	if err != nil {
		return
	}
	// revert C2 with C3 on top
	rv := seen("revert", m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/branches/"+p+"/revert", map[string]any{"ref": c2, "parent_number": 0}))
	if rv.clear() {
		assert.Always(rv.code == 204, "reverting a commit succeeds when no later change touches the same keys",
			map[string]any{"branch": p, "status": rv.code, "body": string(rv.body)})
		if rv.code == 204 {
			want := copyModel(s1)
			want[wk] = dw
			c := m.checkBranch(tc, p, want, map[string]any{"reverted": c2})
			if c.haveList {
				assert.Always(c.listOK, "a revert restores exactly the pre-commit contents of the reverted keys and keeps unrelated later changes", c.det)
			}
			if c.haveRead {
				assert.Always(c.readOK, "a reverted branch serves the exact bytes of the restored objects", c.rdet)
			}
			if have, ok, det := m.parentOf(tc, p, head3); have {
				assert.Always(ok, "a revert adds one commit on top of the previous head", det)
			}
			assert.Sometimes(true, "a revert is applied", nil)
		}
	}
	// cherry-pick C2 onto a branch at C1
	q := fmt.Sprintf("w%d", seq)
	if seen("create-branch", m.c.createBranch(m.node(tc), m.repo, q, c1)).ok() {
		cleanup = append(cleanup, q)
		cp := seen("cherry-pick", m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/branches/"+q+"/cherry-pick", map[string]any{"ref": c2}))
		if cp.clear() {
			assert.Always(cp.code == 201, "cherry-picking a commit onto its own parent state succeeds",
				map[string]any{"branch": q, "status": cp.code, "body": string(cp.body)})
			if cp.code == 201 {
				c := m.checkBranch(tc, q, s2, map[string]any{"picked": c2})
				if c.haveList {
					assert.Always(c.listOK, "a cherry-pick applies exactly the picked commit's changes", c.det)
				}
				if c.haveRead {
					assert.Always(c.readOK, "a cherry-picked branch serves the exact bytes of the picked objects", c.rdet)
				}
				if have, ok, det := m.parentOf(tc, q, c1); have {
					assert.Always(ok, "a cherry-pick adds one commit on top of the previous head", det)
				}
				assert.Sometimes(true, "a cherry-pick is applied", nil)
			}
		}
	}
	// cherry-pick onto a branch that also has an unrelated committed key
	sb := fmt.Sprintf("s%d", seq)
	if seen("create-branch", m.c.createBranch(m.node(tc), m.repo, sb, c1)).ok() {
		cleanup = append(cleanup, sb)
		zk := fmt.Sprintf("v/%d/z", seq)
		dz := mkval(sb, zk, seq, 19)
		if put(sb, zk, dz) {
			if _, ok := commit(sb); ok {
				cp := seen("cherry-pick", m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/branches/"+sb+"/cherry-pick", map[string]any{"ref": c2}))
				if cp.clear() {
					assert.Always(cp.code == 201, "cherry-picking onto a branch with unrelated changes succeeds",
						map[string]any{"branch": sb, "status": cp.code, "body": string(cp.body)})
					if cp.code == 201 {
						want := copyModel(s2)
						want[zk] = dz
						c := m.checkBranch(tc, sb, want, map[string]any{"picked": c2})
						if c.haveList {
							assert.Always(c.listOK, "a cherry-pick keeps the destination's unrelated changes", c.det)
						}
						if c.haveRead {
							assert.Always(c.readOK, "a cherry-pick onto a changed branch serves the exact bytes", c.rdet)
						}
					}
				}
			}
		}
	}
	// cherry-pick onto a branch whose k0 changed differently: a conflict applies nothing
	tb := fmt.Sprintf("x%d", seq)
	if seen("create-branch", m.c.createBranch(m.node(tc), m.repo, tb, c1)).ok() {
		cleanup = append(cleanup, tb)
		dx := mkval(tb, key(0), seq+9000000, 47)
		if put(tb, key(0), dx) {
			if _, ok := commit(tb); ok {
				before, err := m.c.listAPI(m.node(tc), m.repo, tb+"@", "")
				cp := seen("cherry-pick", m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/branches/"+tb+"/cherry-pick", map[string]any{"ref": c2}))
				if err == nil && cp.clear() && cp.code == 409 {
					after, err2 := m.c.listAPI(m.node(tc), m.repo, tb+"@", "")
					if err2 == nil {
						assert.Always(sameMap(before, after), "a cherry-pick that reports a conflict applies none of its changes",
							map[string]any{"branch": tb, "before": len(before), "after": len(after)})
					}
					assert.Sometimes(true, "a cherry-pick reports a conflict", nil)
				}
			}
		}
	}
}

// ---------------------------------------------------------------- branch delete and recreate

// RuleBranchRecreate: a branch deleted and recreated under the same name shows nothing of its predecessor.
func (m *machine) RuleBranchRecreate(tc hegel.TestCase) {
	seq := m.seq.Add(1)
	d := fmt.Sprintf("d%d", seq)
	node := m.node(tc)
	if !seen("create-branch", m.c.createBranch(node, m.repo, d, m.base)).ok() {
		return
	}
	defer m.c.deleteBranch(m.node(tc), m.repo, d)
	n := hegel.Draw(tc, hegel.Integers(2, 5))
	stale := map[string]bool{}
	commitHalf := hegel.Draw(tc, hegel.Booleans())
	for i := 0; i < n; i++ {
		path := fmt.Sprintf("old/%d/k%d", seq, i)
		data := mkval(d, path, seq, 30)
		var ok bool
		if hegel.Draw(tc, hegel.Booleans()) {
			ok = m.c.putS3(m.node(tc), m.repo, d, path, data) == nil
		} else {
			ok = seen("put", m.c.putAPI(m.node(tc), m.repo, d, path, data)).ok()
		}
		if !ok {
			return
		}
		stale[path] = true
		if commitHalf && i == n/2 { // some predecessor keys are committed, the rest stay staged
			if r := seen("commit", m.c.commit(m.node(tc), m.repo, d)); r.code != 201 {
				return
			}
		}
	}
	if dr := seen("delete-branch", m.c.deleteBranch(m.node(tc), m.repo, d)); dr.code != 204 {
		return
	}
	if r := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/branches/"+d, nil, nil, ""); r.clear() {
		assert.Always(r.code == 404, "a deleted branch no longer exists", map[string]any{"branch": d, "status": r.code})
	}
	// recreate from the empty base, or from a commit whose listing is known
	src := m.base
	var want map[string]string
	m.mu.Lock()
	if len(m.order) > 0 && hegel.Draw(tc, hegel.Booleans()) {
		id := m.order[hegel.Draw(tc, hegel.Integers(0, len(m.order)-1))]
		if rec := m.cmts[id]; rec != nil {
			rec.mu.Lock()
			if rec.listing != nil {
				src, want = id, rec.listing
			}
			rec.mu.Unlock()
		}
	}
	m.mu.Unlock()
	if want == nil {
		want = map[string]string{}
	}
	if !seen("create-branch", m.c.createBranch(m.node(tc), m.repo, d, src)).ok() {
		return
	}
	for i := 0; i < 2; i++ {
		l, err := m.c.listAPI(m.node(tc), m.repo, d, "")
		if err == nil {
			assert.Always(sameMap(l, want), "a recreated branch has exactly its source's contents, nothing from the deleted branch",
				map[string]any{"branch": d, "source": src, "want": len(want), "got": keysOf(l)})
		}
		if ls3, err := m.c.listS3(m.node(tc), m.repo, d, ""); err == nil {
			assert.Always(sameMap(ls3, want), "the S3 gateway shows a recreated branch with exactly its source's contents",
				map[string]any{"branch": d, "source": src, "want": len(want), "got": keysOf(ls3)})
		}
	}
	for path := range stale {
		if _, found, ok := m.read(m.node(tc), hegel.Draw(tc, hegel.Booleans()), d, path); ok {
			if _, inSrc := want[path]; !inSrc {
				assert.Always(!found, "an object of a deleted branch is not readable through the recreated branch",
					map[string]any{"branch": d, "path": path})
			}
		}
	}
	// the new branch works normally, and the old keys stay gone after a commit
	fk := fmt.Sprintf("new/%d", seq)
	if seen("put", m.c.putAPI(m.node(tc), m.repo, d, fk, mkval(d, fk, seq, 12))).ok() {
		if r := seen("commit", m.c.commit(m.node(tc), m.repo, d)); r.code == 201 {
			if l, err := m.c.listAPI(m.node(tc), m.repo, d+"@", "old/"); err == nil {
				assert.Always(len(l) == 0, "after a commit, a recreated branch still shows nothing of its predecessor",
					map[string]any{"branch": d, "leaked": keysOf(l)})
			}
		}
	}
	assert.Sometimes(true, "a branch is deleted and recreated under the same name", nil)
}

// ---------------------------------------------------------------- GC rules and retention (offline subset)

// RuleGCRules: garbage-collection rules read back exactly as set, and deleted rules are gone.
func (m *machine) RuleGCRules(tc hegel.TestCase) {
	m.gcmu.Lock()
	defer m.gcmu.Unlock()
	days := hegel.Draw(tc, hegel.Integers(1, 30))
	nb := hegel.Draw(tc, hegel.Integers(0, len(shared)))
	type rule struct {
		Branch string `json:"branch_id"`
		Days   int    `json:"retention_days"`
	}
	want := map[string]int{}
	var rules []rule
	for i := 0; i < nb; i++ {
		dd := hegel.Draw(tc, hegel.Integers(1, 60))
		rules = append(rules, rule{shared[i], dd})
		want[shared[i]] = dd
	}
	body := map[string]any{"default_retention_days": days, "branches": rules}
	if rules == nil {
		body["branches"] = []rule{}
	}
	pr := m.c.json(m.node(tc), "PUT", "/repositories/"+m.repo+"/settings/gc_rules", body)
	if pr.code != 204 || pr.err != nil {
		return
	}
	gr := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/settings/gc_rules", nil, nil, "")
	if gr.ok() {
		var got struct {
			Default  int    `json:"default_retention_days"`
			Branches []rule `json:"branches"`
		}
		_ = json.Unmarshal(gr.body, &got)
		gotM := map[string]int{}
		for _, r := range got.Branches {
			gotM[r.Branch] = r.Days
		}
		same := got.Default == days && len(gotM) == len(want)
		for k, v := range want {
			if gotM[k] != v {
				same = false
			}
		}
		assert.Always(same, "garbage-collection rules read back exactly as they were set",
			map[string]any{"want_default": days, "want": want, "body": string(gr.body)})
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		if dr := m.c.do(m.node(tc), "DELETE", "/repositories/"+m.repo+"/settings/gc_rules", nil, nil, ""); dr.code == 204 && dr.err == nil {
			if g2 := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/settings/gc_rules", nil, nil, ""); g2.clear() {
				assert.Always(g2.code == 404, "deleted garbage-collection rules are gone", map[string]any{"status": g2.code, "body": string(g2.body)})
			}
		}
	}
	assert.Sometimes(true, "garbage-collection rules are set and read back", nil)
}

// RuleGCPrepare: with 7-day retention, the commit list that GC prepares keeps the head of every branch and every commit
// made within the period. Real deletion needs a Spark job and cannot run offline, so this checks the retention decision.
func (m *machine) RuleGCPrepare(tc hegel.TestCase) {
	m.gcmu.Lock()
	defer m.gcmu.Unlock()
	pr := m.c.json(m.node(tc), "PUT", "/repositories/"+m.repo+"/settings/gc_rules", map[string]any{"default_retention_days": 7, "branches": []any{}})
	if pr.code != 204 || pr.err != nil {
		return
	}
	m.mu.Lock()
	ids := append([]string{}, m.order...)
	m.mu.Unlock()
	heads := map[string]string{}
	for _, b := range append(append([]string{}, shared...), integ) {
		if h, err := m.c.headID(m.node(tc), m.repo, b); err == nil && h != "" {
			heads[b] = h
		}
	}
	sr := m.c.do(m.node(tc), "POST", "/repositories/"+m.repo+"/gc/prepare_commits/async", nil, nil, "")
	if sr.code != 202 || sr.err != nil {
		return
	}
	tid := jsonField(sr.body, "id")
	var loc string
	for i := 0; i < 40 && loc == ""; i++ {
		time.Sleep(250 * time.Millisecond)
		st := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/gc/prepare_commits/status", map[string][]string{"id": {tid}}, nil, "")
		if !st.ok() {
			continue
		}
		var d struct {
			Completed bool            `json:"completed"`
			Error     json.RawMessage `json:"error"`
			Result    struct {
				Commits string `json:"gc_commits_location"`
			} `json:"result"`
		}
		if json.Unmarshal(st.body, &d) != nil || !d.Completed {
			continue
		}
		if len(d.Error) > 0 && string(d.Error) != "null" {
			return
		}
		loc = d.Result.Commits
		break
	}
	f, err := os.Open(strings.TrimPrefix(loc, "local://"))
	if err != nil {
		return
	}
	defer f.Close()
	rows, err := csv.NewReader(f).ReadAll()
	if err != nil || len(rows) == 0 {
		return
	}
	kept := map[string]bool{}
	for _, row := range rows[1:] {
		if len(row) >= 2 && row[1] == "false" {
			kept[row[0]] = true
		}
	}
	var lostHeads, lost []string
	for b, h := range heads {
		if !kept[h] {
			lostHeads = append(lostHeads, b)
		}
	}
	for _, id := range ids {
		if !kept[id] {
			lost = append(lost, id)
		}
	}
	assert.Always(len(lostHeads) == 0, "garbage collection keeps the head commit of every branch",
		map[string]any{"branches": lostHeads, "kept": len(kept), "csv": loc})
	assert.Always(len(lost) == 0, "garbage collection keeps every commit made within the retention period",
		map[string]any{"missing": firstN(lost, 5), "count": len(lost), "kept": len(kept), "csv": loc})
	assert.Sometimes(len(heads) > 0 && len(kept) > 0, "the GC commit list is read and checked", map[string]any{"kept": len(kept)})
	if ur := m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/gc/prepare_uncommited", map[string]any{}); ur.code == 201 && ur.err == nil {
		assert.Always(jsonField(ur.body, "run_id") != "", "preparing uncommitted GC data returns a run id", map[string]any{"body": string(ur.body)})
	}
}

// ---------------------------------------------------------------- import

// RuleImport: importing files from a local directory brings in exactly those files, atomically, with their exact bytes.
func (m *machine) RuleImport(tc hegel.TestCase) {
	seq := m.seq.Add(1)
	b := fmt.Sprintf("i%d", seq)
	dir := filepath.Join(importDir, fmt.Sprintf("s%s-%d", m.repo, seq))
	n := hegel.Draw(tc, hegel.Integers(1, 6))
	files := map[string][]byte{} // path relative to the source directory -> bytes
	for i := 0; i < n; i++ {
		rel := fmt.Sprintf("f%d", i)
		if i%3 == 2 {
			rel = fmt.Sprintf("sub/g%d", i)
		}
		files[rel] = mkval("import", rel, seq, hegel.Draw(tc, hegel.SampledFrom([]int{0, 10, 300, 70000})))
	}
	for rel, d := range files {
		full := filepath.Join(dir, rel)
		if os.MkdirAll(filepath.Dir(full), 0o755) != nil || os.WriteFile(full, d, 0o644) != nil {
			return
		}
	}
	defer os.RemoveAll(dir)
	node := m.node(tc)
	if !seen("create-branch", m.c.createBranch(node, m.repo, b, m.base)).ok() {
		return
	}
	defer m.c.deleteBranch(m.node(tc), m.repo, b)
	prefix := fmt.Sprintf("imp/%d/", seq)
	ir := m.c.json(m.node(tc), "POST", "/repositories/"+m.repo+"/branches/"+b+"/import", map[string]any{
		"paths":  []map[string]any{{"type": "common_prefix", "path": "local://" + dir + "/", "destination": prefix}},
		"commit": map[string]any{"message": "import"},
	})
	if ir.code != 202 || ir.err != nil {
		return
	}
	id := jsonField(ir.body, "id")
	pn := m.node(tc)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // the committed view must show none or all of the imported files
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			if l, err := m.c.listAPI(pn, m.repo, b+"@", prefix); err == nil {
				assert.Always(len(l) == 0 || len(l) == len(files), "an import appears atomically: none or all of its objects",
					map[string]any{"branch": b, "seen": len(l), "total": len(files)})
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()
	done, failed := false, false
	for i := 0; i < 80 && !done && !failed; i++ {
		time.Sleep(150 * time.Millisecond)
		st := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/branches/"+b+"/import", map[string][]string{"id": {id}}, nil, "")
		if !st.ok() {
			continue
		}
		var d struct {
			Completed bool            `json:"completed"`
			Error     json.RawMessage `json:"error"`
		}
		if json.Unmarshal(st.body, &d) != nil {
			continue
		}
		if len(d.Error) > 0 && string(d.Error) != "null" {
			failed = true
		}
		done = d.Completed
	}
	close(stop)
	wg.Wait()
	if !done || failed {
		return
	}
	l, err := m.c.listAPI(m.node(tc), m.repo, b+"@", prefix)
	if err != nil {
		return
	}
	got := map[string]bool{}
	for k := range l {
		got[strings.TrimPrefix(k, prefix)] = true
	}
	same := len(got) == len(files)
	for rel := range files {
		if !got[rel] {
			same = false
		}
	}
	assert.Always(same, "an import brings in exactly the source files",
		map[string]any{"branch": b, "want": len(files), "got": len(got)})
	for rel, d := range files {
		if data, found, ok := m.read(m.node(tc), false, b+"@", prefix+rel); ok {
			assert.Always(found && string(data) == string(d), "an imported object has exactly the bytes of its source file",
				map[string]any{"branch": b, "path": rel, "found": found, "want_len": len(d), "got_len": len(data)})
		}
	}
	assert.Sometimes(true, "an import completes", nil)
}
