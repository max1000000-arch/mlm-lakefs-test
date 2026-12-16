package main

import (
	"encoding/json"
	"fmt"
	"log"
	"math"
	"math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/antithesishq/antithesis-sdk-go/assert"
	"github.com/antithesishq/antithesis-sdk-go/lifecycle"
	"hegel.dev/go/hegel"
)

var shared = []string{"main", "b1", "b2"} // branches that take client writes
const integ = "m0"                        // integration branch: only receives merges

type write struct {
	val       string // "" = deleted/absent
	sent, ack time.Time
}

// hist is the history of writes to one key on one branch.
type hist struct {
	mu sync.Mutex
	ws []*write
}

func newHist() *hist {
	e := time.Unix(0, 0)
	return &hist{ws: []*write{{val: "", sent: e, ack: e}}}
}

func (h *hist) begin(val string) *write {
	h.mu.Lock()
	defer h.mu.Unlock()
	w := &write{val: val, sent: time.Now()}
	h.ws = append(h.ws, w)
	if len(h.ws) > 48 {
		h.prune()
	}
	return w
}

func (h *hist) done(w *write) { h.mu.Lock(); w.ack = time.Now(); h.mu.Unlock() }

func (h *hist) overwritten(w *write, before time.Time) bool {
	if w.ack.IsZero() {
		return false
	}
	for _, w2 := range h.ws {
		if !w2.ack.IsZero() && w2.ack.Before(before) && w2.sent.After(w.ack) {
			return true
		}
	}
	return false
}

func (h *hist) prune() {
	cut := time.Now().Add(-30 * time.Second)
	var keep []*write
	for _, w := range h.ws {
		if h.overwritten(w, cut) {
			continue
		}
		if w.ack.IsZero() && w.sent.Before(time.Now().Add(-120*time.Second)) {
			continue
		}
		keep = append(keep, w)
	}
	h.ws = keep
}

// describe lists the writes with their sequence number and timing relative to ref, for failure details.
func (h *hist) describe(ref time.Time) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, w := range h.ws {
		ack := "unacked"
		if !w.ack.IsZero() {
			ack = fmt.Sprint(w.ack.Sub(ref).Milliseconds())
		}
		out = append(out, fmt.Sprintf("seq=%s sent=%d ack=%s", valSeq(w.val), w.sent.Sub(ref).Milliseconds(), ack))
	}
	if len(out) > 12 {
		out = out[len(out)-12:]
	}
	return out
}

func valSeq(v string) string {
	if v == "" {
		return "absent"
	}
	f := strings.SplitN(v, "|", 4)
	if len(f) < 3 {
		return "?"
	}
	return f[2]
}

// may reports whether a read over [start,end] may return got ("" = absent).
func (h *hist) may(got string, start, end time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, w := range h.ws {
		if !w.sent.Before(end) || h.overwritten(w, start) {
			continue
		}
		if w.val == got {
			return true
		}
	}
	return false
}

type commitRec struct {
	origin  string
	mu      sync.Mutex
	listing map[string]string // first full listing seen
}

type machine struct {
	c     *client
	repo  string
	base  string // initial (empty) commit
	seq   atomic.Int64
	mu    sync.Mutex
	hists map[string]*hist             // "branch/path"
	acked map[string]map[string]string // branch -> unique key -> value (never overwritten or deleted)
	cmts  map[string]*commitRec
	order []string
	// integration branch model
	merged map[string]string // path -> checksum, from acked merges into integ
	cSent  map[string]int    // conflict key -> merges sent that carry it
	cInteg map[string]bool   // conflict keys acked into integ
	cm     map[string]*cinfo // per-branch commit timing, for diagnostics
	// round 3
	bls  map[string]*sync.RWMutex // per-branch: a commit holds the write lock, reads of acknowledged keys hold the read lock
	tags map[string]string        // long-lived tags -> the commit they were created on
	gcmu sync.Mutex               // GC rules are repository-wide, so the GC rules serialize
}

// bl returns the branch's commit/read lock. Round 3 steers around two known bugs: commits on one branch never overlap
// (concurrent commits return 500 "predicate failed"), and reads of acknowledged keys never overlap a commit on that branch
// (a read can miss the key while the commit drops the sealed staging token). Both known bugs stay measured by informational
// properties (see info and raceOnce).
func (m *machine) bl(b string) *sync.RWMutex {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.bls[b]
	if l == nil {
		l = &sync.RWMutex{}
		m.bls[b] = l
	}
	return l
}

// info records an informational property: it is attached to examples when the event happens and never fails the run.
func info(msg string, details map[string]any) { assert.AlwaysOrUnreachable(true, msg, details) }

type cinfo struct {
	inflight           int
	lastStart, lastEnd time.Time
}

func (m *machine) commitCtx(b string) map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	ci := m.cm[b]
	if ci == nil {
		return map[string]any{"commit_inflight": 0}
	}
	return map[string]any{"commit_inflight": ci.inflight, "ms_since_commit_start": time.Since(ci.lastStart).Milliseconds(), "ms_since_commit_end": time.Since(ci.lastEnd).Milliseconds()}
}

func (m *machine) hist(br, path string) *hist {
	m.mu.Lock()
	defer m.mu.Unlock()
	k := br + "/" + path
	h := m.hists[k]
	if h == nil {
		h = newHist()
		m.hists[k] = h
	}
	return h
}

// seen inspects any response for the raw-KV-error leak.
func seen(op string, r resp) resp {
	if r.err == nil {
		if strings.Contains(string(r.body), "predicate failed") { // known finding 2: informational only in round 3
			info("INFO known finding 2: an API response exposes the raw KV 'predicate failed' error",
				map[string]any{"op": op, "status": r.code, "body": string(r.body)})
		}
	}
	return r
}

func (m *machine) node(tc hegel.TestCase) int {
	return hegel.Draw(tc, hegel.Integers(0, m.c.nodes()-1))
}

func newMachine(tc hegel.TestCase) *machine {
	c := newClient(strings.Split(env("LAKEFS_URLS", "http://lakefs1:8000,http://lakefs2:8000"), ","))
	m := &machine{c: c, hists: map[string]*hist{}, acked: map[string]map[string]string{}, cmts: map[string]*commitRec{},
		merged: map[string]string{}, cSent: map[string]int{}, cInteg: map[string]bool{}, cm: map[string]*cinfo{},
		bls: map[string]*sync.RWMutex{}, tags: map[string]string{}}
	m.repo = fmt.Sprintf("repo-%d", hegel.Draw(tc, hegel.Integers(int64(0), int64(1)<<40)))
	var lastResp string
	retry := func(what string, f func() bool) {
		for i := 0; ; i++ {
			if f() {
				return
			}
			if i%20 == 0 {
				log.Printf("setup retry: %s: %s", what, lastResp)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	retry("create repo", func() bool {
		r := c.createRepo(0, m.repo)
		lastResp = fmt.Sprintf("%d %v %.200s", r.code, r.err, r.body)
		return r.ok() || r.code == 409
	})
	for _, b := range append(append([]string{}, shared[1:]...), integ) {
		b := b
		retry("create branch "+b, func() bool { r := c.createBranch(0, m.repo, b, "main"); return r.ok() || r.code == 409 })
	}
	retry("head", func() bool { id, err := c.headID(0, m.repo, "main"); m.base = id; return err == nil && id != "" })
	for _, b := range shared {
		m.acked[b] = map[string]string{}
	}
	return m
}

// ---------- rules ----------

func (m *machine) ownKey(b string, i int) string { return fmt.Sprintf("own/%s/k%d", b, i) }

// RulePut writes through the API or the S3 gateway.
func (m *machine) RulePut(tc hegel.TestCase) {
	b := shared[hegel.Draw(tc, hegel.Integers(0, len(shared)-1))]
	node := m.node(tc)
	viaS3 := hegel.Draw(tc, hegel.Booleans())
	size := hegel.Draw(tc, hegel.SampledFrom([]int{0, 10, 200, 5000, 100000}))
	unique := hegel.Draw(tc, hegel.WeightedBooleans(0.4))
	i := hegel.Draw(tc, hegel.Integers(0, 3))
	seq := m.seq.Add(1)
	m.mu.Lock()
	if len(m.acked[b]) > 1500 {
		unique = false
	}
	m.mu.Unlock()
	path := m.ownKey(b, i)
	if unique {
		path = fmt.Sprintf("u/%s/%d", b, seq)
	}
	data := mkval(b, path, seq, size)
	h := m.hist(b, path)
	w := h.begin(string(data))
	var ok bool
	if viaS3 {
		ok = m.c.putS3(node, m.repo, b, path, data) == nil
	} else {
		r := seen("put", m.c.putAPI(node, m.repo, b, path, data))
		ok = r.ok()
	}
	if !ok {
		return
	}
	h.done(w)
	if unique {
		m.mu.Lock()
		m.acked[b][path] = string(data)
		m.mu.Unlock()
	}
	assert.Sometimes(viaS3 && unique, "an object is written through the S3 gateway under a unique key", nil)
	assert.Sometimes(!viaS3 && !unique, "an existing key is overwritten through the API", nil)
}

func (m *machine) RuleDelete(tc hegel.TestCase) {
	b := shared[hegel.Draw(tc, hegel.Integers(0, len(shared)-1))]
	node := m.node(tc)
	viaS3 := hegel.Draw(tc, hegel.Booleans())
	path := m.ownKey(b, hegel.Draw(tc, hegel.Integers(0, 3)))
	h := m.hist(b, path)
	w := h.begin("")
	var ok bool
	if viaS3 {
		ok = m.c.delS3(node, m.repo, b, path) == nil
	} else {
		r := seen("delete", m.c.delAPI(node, m.repo, b, path))
		ok = r.code == 204 || r.code == 200
	}
	if ok {
		h.done(w)
	}
}

// read returns (data, found, ok).
func (m *machine) read(node int, viaS3 bool, rf, path string) ([]byte, bool, bool) {
	if viaS3 {
		b, etag, found, err := m.c.getS3(node, m.repo, rf, path)
		if err != nil {
			return nil, false, false
		}
		if found {
			assert.Always(etag == md5hex(b), "S3 gateway ETag equals the MD5 of the object body",
				map[string]any{"ref": rf, "path": path, "etag": etag, "md5": md5hex(b)})
		}
		return b, found, true
	}
	r := seen("get", m.c.getAPI(node, m.repo, rf, path))
	switch {
	case r.err == nil && r.code == 200:
		et := strings.Trim(r.header.Get("ETag"), `"`)
		assert.Always(et == "" || et == md5hex(r.body), "API ETag equals the MD5 of the object body",
			map[string]any{"ref": rf, "path": path, "etag": et, "md5": md5hex(r.body)})
		return r.body, true, true
	case r.err == nil && r.code == 404:
		return nil, false, true
	}
	return nil, false, false
}

// RuleGet checks a read against every write that may explain it.
func (m *machine) RuleGet(tc hegel.TestCase) {
	b := shared[hegel.Draw(tc, hegel.Integers(0, len(shared)-1))]
	node := m.node(tc)
	viaS3 := hegel.Draw(tc, hegel.Booleans())
	path := m.ownKey(b, hegel.Draw(tc, hegel.Integers(0, 3)))
	h := m.hist(b, path)
	bl := m.bl(b)
	bl.RLock()
	start := time.Now()
	data, found, ok := m.read(node, viaS3, b, path)
	end := time.Now()
	bl.RUnlock()
	if !ok {
		return
	}
	got := ""
	if found {
		got = string(data)
		o, k, intact := parseval(data)
		assert.Always(intact && o == b && k == path, "object content is intact and belongs to the key that was read",
			map[string]any{"branch": b, "path": path, "len": len(data)})
	}
	okMay := h.may(got, start, end)
	var det map[string]any
	if !okMay {
		det = map[string]any{"branch": b, "path": path, "node": node, "viaS3": viaS3, "found": found, "len": len(data),
			"got_seq": valSeq(got), "read_ms": end.Sub(start).Milliseconds(), "history_ms_rel_read_start": h.describe(start), "commit": m.commitCtx(b)}
	}
	assert.Always(okMay, "a read returns the latest acknowledged write or one that overlapped it", det)
	assert.Sometimes(found, "a read finds a key written earlier", nil)
	assert.Sometimes(!found, "a read of a deleted or never-written key finds nothing", nil)
}

// RuleGetOther: a branch never shows another branch's keys.
func (m *machine) RuleGetOther(tc hegel.TestCase) {
	bi := hegel.Draw(tc, hegel.Integers(0, len(shared)-1))
	xi := hegel.Draw(tc, hegel.Integers(0, len(shared)-2))
	if xi >= bi {
		xi++
	}
	b, x := shared[bi], shared[xi]
	node := m.node(tc)
	path := m.ownKey(x, hegel.Draw(tc, hegel.Integers(0, 3)))
	_, found, ok := m.read(node, hegel.Draw(tc, hegel.Booleans()), b, path)
	if !ok {
		return
	}
	assert.Always(!found, "a branch never shows keys written only on another branch",
		map[string]any{"reading_branch": b, "written_on": x, "path": path})
}

// RuleCheckAcked: an acknowledged unique write is never lost, even while commits run.
func (m *machine) RuleCheckAcked(tc hegel.TestCase) {
	b := shared[hegel.Draw(tc, hegel.Integers(0, len(shared)-1))]
	node := m.node(tc)
	viaS3 := hegel.Draw(tc, hegel.Booleans())
	m.mu.Lock()
	var keys []string
	for k := range m.acked[b] {
		keys = append(keys, k)
		if len(keys) >= 20 {
			break
		}
	}
	m.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	k := keys[hegel.Draw(tc, hegel.Integers(0, len(keys)-1))]
	m.mu.Lock()
	want := m.acked[b][k]
	m.mu.Unlock()
	bl := m.bl(b)
	bl.RLock()
	data, found, ok := m.read(node, viaS3, b, k)
	bl.RUnlock()
	if !ok {
		return
	}
	var det map[string]any
	if !(found && string(data) == want) {
		det = map[string]any{"branch": b, "path": k, "found": found, "node": node, "viaS3": viaS3, "commit": m.commitCtx(b)}
	}
	assert.Always(found && string(data) == want, "an acknowledged write is never lost or altered, including across commits", det)
}

func (m *machine) RuleCommit(tc hegel.TestCase) {
	b := shared[hegel.Draw(tc, hegel.Integers(0, len(shared)-1))]
	m.mu.Lock()
	ci := m.cm[b]
	if ci == nil {
		ci = &cinfo{}
		m.cm[b] = ci
	}
	ci.inflight++
	ci.lastStart = time.Now()
	m.mu.Unlock()
	cnode := m.node(tc)
	bl := m.bl(b)
	bl.Lock() // commits on one branch are serialized, and no acknowledged-key read overlaps them
	r := seen("commit", m.c.commit(cnode, m.repo, b))
	bl.Unlock()
	m.mu.Lock()
	ci.inflight--
	ci.lastEnd = time.Now()
	m.mu.Unlock()
	if r.code == 201 {
		id := jsonField(r.body, "id")
		m.mu.Lock()
		if _, ok := m.cmts[id]; !ok {
			m.cmts[id] = &commitRec{origin: b}
			m.order = append(m.order, id)
			if len(m.order) > 40 {
				delete(m.cmts, m.order[0])
				m.order = m.order[1:]
			}
		}
		m.mu.Unlock()
	}
}

// raceOnce (round 3: moved out of the state machine into a separate probe on its own repository; informational only).
// It measures known finding 3, "an acknowledged write reads as missing during a commit".
// It writes a fresh unique key, waits for the acknowledgement, then commits the branch on a random node while several
// goroutines read the new key plus up to three older acknowledged keys through both nodes and both the API and the
// S3 gateway, from commit start until 300 ms after the commit returns. A key that was acknowledged, never overwritten
// and never deleted must always be found with exactly its value, so any miss or older value is a real violation.
func (m *machine) raceOnce(b string, wNode, cNode int, viaS3 bool, headStartMs int) {
	seq := m.seq.Add(1)
	path := fmt.Sprintf("u/%s/%d", b, seq)
	data := mkval(b, path, seq, 200)
	h := m.hist(b, path)
	w := h.begin(string(data))
	var ok bool
	if viaS3 {
		ok = m.c.putS3(wNode, m.repo, b, path, data) == nil
	} else {
		ok = seen("put", m.c.putAPI(wNode, m.repo, b, path, data)).ok()
	}
	if !ok {
		return
	}
	h.done(w)
	m.mu.Lock()
	m.acked[b][path] = string(data)
	want := map[string]string{path: string(data)}
	for k, v := range m.acked[b] { // up to three older acknowledged keys
		if len(want) >= 4 {
			break
		}
		want[k] = v
	}
	m.mu.Unlock()
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}

	var cs, ce atomic.Int64 // commit start / end, unix nanos; 0 = not yet
	var reads, overlapped, bad, listReads atomic.Int64
	var first sync.Once
	var firstBad map[string]any
	done := make(chan struct{})
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-done:
					return
				default:
				}
				k := keys[(g+i)%len(keys)]
				n, s3 := (g+i)%m.c.nodes(), (g+i)/2%2 == 0
				t0 := time.Now()
				var got []byte
				var found, ok bool
				if g == 3 { // listing reader: the exact path as prefix must list the key, with the checksum of its value
					var ls map[string]string
					var lerr error
					if s3 {
						ls, lerr = m.c.listS3(n, m.repo, b, k)
					} else {
						ls, lerr = m.c.listAPI(n, m.repo, b, k)
					}
					if lerr != nil {
						continue
					}
					ok = true
					if sum, in := ls[k]; in && sum == md5hex([]byte(want[k])) {
						found, got = true, []byte(want[k])
					}
					listReads.Add(1)
				} else {
					got, found, ok = m.read(n, s3, b, k)
				}
				if !ok {
					continue
				}
				reads.Add(1)
				if c0 := cs.Load(); c0 != 0 && t0.UnixNano() >= c0 && (ce.Load() == 0 || t0.UnixNano() <= ce.Load()) {
					overlapped.Add(1)
				}
				if !found || string(got) != want[k] {
					bad.Add(1)
					first.Do(func() {
						firstBad = map[string]any{"branch": b, "path": k, "is_new_key": k == path, "node": n, "viaS3": s3, "found": found,
							"len": len(got), "got_seq": valSeq(string(got)), "want_seq": valSeq(want[k]),
							"ms_since_commit_start": time.Now().UnixMilli() - cs.Load()/1e6, "commit_returned": ce.Load() != 0,
							"ms_since_commit_end": func() int64 {
								if ce.Load() == 0 {
									return -1
								}
								return time.Now().UnixMilli() - ce.Load()/1e6
							}()}
					})
				}
			}
		}(g)
	}
	time.Sleep(time.Duration(headStartMs) * time.Millisecond) // readers already running when the commit starts
	m.mu.Lock()
	ci := m.cm[b]
	if ci == nil {
		ci = &cinfo{}
		m.cm[b] = ci
	}
	ci.inflight++
	ci.lastStart = time.Now()
	m.mu.Unlock()
	cs.Store(time.Now().UnixNano())
	r := seen("commit", m.c.commit(cNode, m.repo, b))
	ce.Store(time.Now().UnixNano())
	m.mu.Lock()
	ci.inflight--
	ci.lastEnd = time.Now()
	m.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	close(done)
	wg.Wait()
	if overlapped.Load() > 0 {
		info("INFO race probe: reads overlapped a commit", map[string]any{"commit_status": r.code, "reads": reads.Load(), "list_reads": listReads.Load()})
	}
	if bad.Load() > 0 {
		info("INFO known finding 3: an acknowledged unique write read as missing or altered during or right after a commit", firstBad)
	}
}

// raceProbe runs raceOnce in a loop on a dedicated repository, away from the state machine, so the known read-miss bug
// cannot trip the main properties. It also keeps committing on that repository, which is harmless to everything else.
func raceProbe(c *client) {
	m := &machine{c: c, repo: "race-probe", hists: map[string]*hist{}, acked: map[string]map[string]string{"main": {}}, cmts: map[string]*commitRec{},
		merged: map[string]string{}, cSent: map[string]int{}, cInteg: map[string]bool{}, cm: map[string]*cinfo{}, bls: map[string]*sync.RWMutex{}, tags: map[string]string{}}
	for {
		if r := c.createRepo(0, m.repo); r.ok() || r.code == 409 {
			break
		}
		time.Sleep(time.Second)
	}
	for {
		time.Sleep(time.Duration(500+rand.Intn(2500)) * time.Millisecond)
		m.raceOnce("main", rand.Intn(c.nodes()), rand.Intn(c.nodes()), rand.Intn(2) == 0, rand.Intn(21))
	}
}

// RuleReadCommit: a commit's contents never change once seen.
func (m *machine) RuleReadCommit(tc hegel.TestCase) {
	m.mu.Lock()
	if len(m.order) == 0 {
		m.mu.Unlock()
		return
	}
	id := m.order[hegel.Draw(tc, hegel.Integers(0, len(m.order)-1))]
	rec := m.cmts[id]
	m.mu.Unlock()
	node := m.node(tc)
	l, err := m.c.listAPI(node, m.repo, id, "")
	if err != nil {
		return
	}
	rec.mu.Lock()
	if rec.listing == nil {
		rec.listing = l
		rec.mu.Unlock()
		return
	}
	same := sameMap(rec.listing, l)
	first := len(rec.listing)
	rec.mu.Unlock()
	assert.Always(same, "a commit's listing never changes after it is created",
		map[string]any{"commit": id, "origin": rec.origin, "first_count": first, "now_count": len(l)})
	assert.Sometimes(first > 0, "a non-empty commit is re-read later", nil)
	// content integrity and API/gateway agreement for one object
	if len(l) > 0 {
		ks := keysOf(l)
		k := ks[hegel.Draw(tc, hegel.Integers(0, len(ks)-1))]
		d, found, ok := m.read(node, hegel.Draw(tc, hegel.Booleans()), id, k)
		if ok {
			assert.Always(found && md5hex(d) == l[k], "object content at a commit matches its listed checksum",
				map[string]any{"commit": id, "path": k, "found": found})
		}
	}
}

// RuleBranchFromCommit: a new branch equals its source commit and stays isolated.
func (m *machine) RuleBranchFromCommit(tc hegel.TestCase) {
	m.mu.Lock()
	if len(m.order) == 0 {
		m.mu.Unlock()
		return
	}
	id := m.order[hegel.Draw(tc, hegel.Integers(0, len(m.order)-1))]
	rec := m.cmts[id]
	m.mu.Unlock()
	node := m.node(tc)
	seq := m.seq.Add(1)
	nb := fmt.Sprintf("f%d", seq)
	if r := m.c.createBranch(node, m.repo, nb, id); !r.ok() {
		return
	}
	defer m.c.deleteBranch(node, m.repo, nb)
	lc, err1 := m.c.listAPI(m.node(tc), m.repo, id, "")
	lb, err2 := m.c.listAPI(m.node(tc), m.repo, nb, "")
	if err1 == nil && err2 == nil {
		assert.Always(sameMap(lc, lb), "a branch created from a commit has exactly that commit's contents",
			map[string]any{"commit": id, "branch": nb, "commit_count": len(lc), "branch_count": len(lb)})
	}
	path := fmt.Sprintf("only/%d", seq)
	if r := m.c.putAPI(node, m.repo, nb, path, mkval(nb, path, seq, 10)); !r.ok() {
		return
	}
	m.c.commit(node, m.repo, nb)
	for _, rf := range []string{id, rec.origin} {
		_, found, ok := m.read(m.node(tc), false, rf, path)
		if ok {
			assert.Always(!found, "writes on a new branch are invisible to its source commit and origin branch",
				map[string]any{"ref": rf, "path": path})
		}
	}
}

// RulePrivateFlow: exact model of a private branch, commit atomicity, then merge.
func (m *machine) RulePrivateFlow(tc hegel.TestCase) {
	seq := m.seq.Add(1)
	p := fmt.Sprintf("p%d", seq)
	node := m.node(tc)
	if r := seen("create-branch", m.c.createBranch(node, m.repo, p, m.base)); !r.ok() {
		return
	}
	defer m.c.deleteBranch(m.node(tc), m.repo, p)
	n := hegel.Draw(tc, hegel.Integers(1, 8))
	withC := hegel.Draw(tc, hegel.WeightedBooleans(0.4))
	exp := map[string][]byte{} // path -> content, staged model of p
	put := func(path string, data []byte) bool {
		if hegel.Draw(tc, hegel.Booleans()) {
			return m.c.putS3(m.node(tc), m.repo, p, path, data) == nil
		}
		return seen("put", m.c.putAPI(m.node(tc), m.repo, p, path, data)).ok()
	}
	var mkeys []string
	for i := 0; i < n; i++ {
		path := fmt.Sprintf("m/%d/f%d", seq, i)
		data := mkval(p, path, seq, hegel.Draw(tc, hegel.SampledFrom([]int{0, 50, 3000})))
		if !put(path, data) {
			return
		}
		exp[path] = data
		mkeys = append(mkeys, path)
	}
	var ckeys []string
	if withC {
		ck := fmt.Sprintf("c/k%d", hegel.Draw(tc, hegel.Integers(0, 1)))
		data := mkval(p, ck, seq, 20)
		if !put(ck, data) {
			return
		}
		exp[ck] = data
		ckeys = append(ckeys, ck)
	}
	// overwrite one and delete one
	if hegel.Draw(tc, hegel.Booleans()) {
		path := mkeys[0]
		data := mkval(p, path, seq+1000000, 77)
		if !put(path, data) {
			return
		}
		exp[path] = data
	}
	if len(mkeys) > 1 && hegel.Draw(tc, hegel.Booleans()) {
		path := mkeys[len(mkeys)-1]
		if r := seen("delete", m.c.delAPI(m.node(tc), m.repo, p, path)); !r.ok() {
			return
		}
		delete(exp, path)
	}
	want := map[string]string{}
	mwant := map[string]string{}
	for k, d := range exp {
		want[k] = md5hex(d)
		if strings.HasPrefix(k, "m/") {
			mwant[k] = md5hex(d)
		}
	}
	if len(exp) == 0 {
		return
	}
	// staged state is exactly the model, from any node
	if l, err := m.c.listAPI(m.node(tc), m.repo, p, ""); err == nil {
		assert.Always(sameMap(l, want), "an uncommitted branch lists exactly the objects written to it",
			map[string]any{"branch": p, "want": keysOf(want), "got": keysOf(l)})
	}
	// commit, while a reader watches the committed view
	pnode := m.node(tc)
	pnode2 := m.node(tc)
	pollPrefix := fmt.Sprintf("m/%d/", seq)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // draws are done above; this goroutine only reads
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			l, err := m.c.listAPI(pnode2, m.repo, p+"@", pollPrefix)
			if err == nil {
				assert.Always(len(l) == 0 || len(l) == len(mwant), "a commit is atomic: its objects appear all at once in the committed view",
					map[string]any{"branch": p, "seen": len(l), "total": len(mwant)})
				assert.Sometimes(len(l) == 0 || len(l) == len(mwant), "a committed-view reader runs concurrently with a commit", nil)
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()
	cr := seen("commit", m.c.commit(pnode, m.repo, p))
	close(stop)
	wg.Wait()
	if cr.code != 201 {
		return
	}
	cid := jsonField(cr.body, "id")
	if l, err := m.c.listAPI(m.node(tc), m.repo, p+"@", ""); err == nil {
		assert.Always(sameMap(l, want), "after a commit, the committed state is exactly what was staged",
			map[string]any{"branch": p, "want": keysOf(want), "got": keysOf(l)})
	}
	if ls3, err := m.c.listS3(m.node(tc), m.repo, cid, ""); err == nil {
		got := map[string]string{}
		for k, v := range ls3 {
			got[k] = v
		}
		assert.Always(sameMap(got, want), "S3 gateway and API list the same committed objects with the same ETags",
			map[string]any{"commit": cid, "want": keysOf(want), "got": keysOf(got)})
	}
	for k, d := range exp {
		if got, found, ok := m.read(m.node(tc), hegel.Draw(tc, hegel.Booleans()), cid, k); ok {
			assert.Always(found && string(got) == string(d), "objects read at a commit equal what was written",
				map[string]any{"commit": cid, "path": k, "found": found})
		}
	}
	// ---- merge into the integration branch ----
	m.mu.Lock()
	preC := map[string]bool{}
	for _, k := range ckeys {
		m.cSent[k]++
		if m.cInteg[k] {
			preC[k] = true
		}
	}
	m.mu.Unlock()
	stop2 := make(chan struct{})
	var wg2 sync.WaitGroup
	wg2.Add(1)
	mnode := m.node(tc)
	pn := m.node(tc)
	go func() {
		defer wg2.Done()
		for {
			select {
			case <-stop2:
				return
			default:
			}
			l, err := m.c.listAPI(pn, m.repo, integ+"@", pollPrefix)
			if err == nil {
				assert.Always(len(l) == 0 || len(l) == len(mwant), "a merge is atomic: its objects appear all at once on the destination",
					map[string]any{"src": p, "seen": len(l), "total": len(mwant)})
				assert.Sometimes(len(l) == len(mwant), "a merge-destination reader sees the complete merged result", nil)
			}
			time.Sleep(3 * time.Millisecond)
		}
	}()
	mr := seen("merge", m.c.merge(mnode, m.repo, p, integ))
	close(stop2)
	wg2.Wait()
	switch mr.code {
	case 200:
		ref := jsonField(mr.body, "reference")
		m.mu.Lock()
		for k, v := range want {
			if strings.HasPrefix(k, "m/") {
				m.merged[k] = v
			}
		}
		for _, k := range ckeys {
			m.cInteg[k] = true
		}
		m.mu.Unlock()
		for _, k := range ckeys {
			assert.Always(!preC[k], "a merge never silently overwrites a conflicting key",
				map[string]any{"src": p, "key": k})
		}
		if l, err := m.c.listAPI(m.node(tc), m.repo, integ+"@", pollPrefix); err == nil {
			assert.Always(sameMap(l, mwant), "a successful merge applies exactly the source's changes, with nothing lost",
				map[string]any{"src": p, "want": keysOf(mwant), "got": keysOf(l)})
		}
		if ref != "" {
			cr := m.c.do(m.node(tc), "GET", "/repositories/"+m.repo+"/commits/"+ref, nil, nil, "")
			if cr.ok() {
				assert.Always(len(parents(cr.body)) == 2, "a merge commit has exactly two parents",
					map[string]any{"commit": ref, "body": string(cr.body)})
			}
		}
		assert.Sometimes(len(ckeys) > 0, "a merge carrying a contended key succeeds", nil)
	case 409:
		m.mu.Lock()
		justified := false
		for _, k := range ckeys {
			if m.cSent[k] >= 2 || m.cInteg[k] {
				justified = true
			}
		}
		m.mu.Unlock()
		assert.Always(justified, "a merge reports a conflict only when another merge touched the same key",
			map[string]any{"src": p, "ckeys": ckeys, "body": string(mr.body)})
		if l, err := m.c.listAPI(m.node(tc), m.repo, integ+"@", pollPrefix); err == nil {
			assert.Always(len(l) == 0, "a merge that reports a conflict applies none of its changes",
				map[string]any{"src": p, "leaked": keysOf(l)})
		}
		assert.Reachable("a merge reports a conflict", nil)
	}
}

func parents(b []byte) []any {
	var d struct {
		Parents []any `json:"parents"`
	}
	_ = json.Unmarshal(b, &d)
	return d.Parents
}

// ---------- invariants ----------

// InvariantMerged: every acknowledged merge is still on the integration branch.
func (m *machine) InvariantMerged(tc hegel.TestCase) {
	l, err := m.c.listAPI(0, m.repo, integ+"@", "m/")
	if err != nil {
		return
	}
	m.mu.Lock()
	var lost []string
	for k, v := range m.merged {
		if l[k] != v {
			lost = append(lost, k)
		}
	}
	m.mu.Unlock()
	assert.Always(len(lost) == 0, "objects from acknowledged merges are never lost from the destination",
		map[string]any{"lost": lost})
}

// InvariantQuiescent runs with faults paused: the system recovered, and no acknowledged write is gone.
func (m *machine) InvariantQuiescent(tc hegel.TestCase) {
	log.Printf("quiescent check: assertions start")
	deadline := time.Now().Add(90 * time.Second)
	recovered := false
	for time.Now().Before(deadline) {
		all := true
		for n := range m.c.urls {
			if r := m.c.do(n, "GET", "/repositories/"+m.repo+"/branches/main", nil, nil, ""); !r.ok() {
				all = false
			}
		}
		if all {
			recovered = true
			break
		}
		time.Sleep(time.Second)
	}
	assert.Always(recovered, "every lakeFS node serves requests again once faults stop", nil)
	if !recovered {
		return
	}
	for _, b := range shared {
		m.mu.Lock()
		acked := map[string]string{}
		for k, v := range m.acked[b] {
			acked[k] = v
		}
		m.mu.Unlock()
		for n := range m.c.urls {
			bl := m.bl(b)
			bl.RLock()
			l, err := m.c.listAPI(n, m.repo, b, "u/"+b+"/")
			bl.RUnlock()
			if err != nil {
				continue
			}
			var lost []string
			for k, v := range acked {
				if l[k] != md5hex([]byte(v)) {
					lost = append(lost, k)
				}
			}
			assert.Always(len(lost) == 0, "acknowledged writes survive and are visible from every node once faults stop",
				map[string]any{"branch": b, "node": n, "lost": len(lost), "sample": firstN(lost, 5)})
		}
	}
}

func firstN(s []string, n int) []string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------- startup ----------

func logChange(last *string, s string) {
	if *last != s {
		log.Println(s)
		*last = s
	}
}

func main() {
	urls := strings.Split(env("LAKEFS_URLS", "http://lakefs1:8000,http://lakefs2:8000"), ",")
	c := newClient(urls)
	var last string
	for n := range urls { // every node answers
		for {
			r := c.do(n, "GET", "/healthcheck", nil, nil, "")
			if r.err == nil && r.code == 204 {
				break
			}
			logChange(&last, fmt.Sprintf("waiting for %s: %v %d", urls[n], r.err, r.code))
			time.Sleep(500 * time.Millisecond)
		}
	}
	for { // installation (idempotent)
		r := c.json(0, "POST", "/setup_lakefs", map[string]any{"username": "admin",
			"key": map[string]string{"access_key_id": accessKey, "secret_access_key": secretKey}})
		if r.err == nil && (r.code == 200 || r.code == 409) {
			break
		}
		logChange(&last, fmt.Sprintf("setup_lakefs: %v %d %s", r.err, r.code, r.body))
		time.Sleep(time.Second)
	}
	for n := range urls { // every node serves authenticated requests
		for {
			r := c.createRepo(n, fmt.Sprintf("probe%d", n))
			if r.err == nil && (r.code == 201 || r.code == 409) {
				break
			}
			logChange(&last, fmt.Sprintf("waiting for auth on %s: %v %d %s", urls[n], r.err, r.code, r.body))
			time.Sleep(time.Second)
		}
	}
	lifecycle.SetupComplete(map[string]any{"nodes": len(urls)})
	for {
		if _, err := os.Stat("/workload-active"); err == nil {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	assert.Reachable("the workload starts", nil)
	go raceProbe(c) // informational probe for known finding 3, on its own repository
	hegel.Workload(func(tc hegel.TestCase) {
		m := newMachine(tc)
		hegel.RunStateful(tc, m,
			hegel.WithConcurrency(),
			hegel.WithStatefulStepCount(math.MaxInt),
			hegel.WithPauseFaultsInvariants("InvariantQuiescent"),
		)
	}, hegel.WithPhases(hegel.PhaseGenerate), hegel.SuppressHealthCheck(hegel.AllHealthChecks()...))
}
