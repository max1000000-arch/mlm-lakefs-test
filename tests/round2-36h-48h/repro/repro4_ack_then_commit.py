#!/usr/bin/env python3
"""lakeFS v1.88.0: a key whose write was acknowledged reads as 404 while a commit on the same branch is in flight.
Loop: PUT a fresh key (acknowledged, never overwritten or deleted), then commit the branch while reader threads
poll that key (and a few older acknowledged keys) on every node until shortly after the commit returns.
Any 404 is a violation. Env: LAKEFS=http://h:p,http://h:p (all nodes), ITERS (default 300), READERS (default 4).
Prints the miss count and the timing of the first misses relative to the commit."""
import base64, json, os, threading, time, urllib.request, urllib.error, urllib.parse, uuid
NODES = os.environ.get("LAKEFS", "http://localhost:8771,http://localhost:8772").split(",")
ITERS, READERS = int(os.environ.get("ITERS", "300")), int(os.environ.get("READERS", "4"))
AUTH = "Basic " + base64.b64encode(b"AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY").decode()
def call(node, method, path, body=None, headers=None):
    req = urllib.request.Request(NODES[node] + "/api/v1" + path, data=body, method=method, headers={"Authorization": AUTH, **(headers or {})})
    try:
        with urllib.request.urlopen(req, timeout=30) as r: return r.status, r.read()
    except urllib.error.HTTPError as e: return e.code, e.read()
def put(node, repo, key, data):
    b = uuid.uuid4().hex
    body = (f"--{b}\r\nContent-Disposition: form-data; name=\"content\"; filename=\"f\"\r\n\r\n").encode() + data + f"\r\n--{b}--\r\n".encode()
    return call(node, "POST", f"/repositories/{repo}/branches/main/objects?path={urllib.parse.quote(key)}", body, {"Content-Type": f"multipart/form-data; boundary={b}"})[0]
LIST = os.environ.get("MODE", "get") == "list"   # MODE=list: read through the listing API instead of GET object
def get(node, repo, key):
    if LIST:
        c, body = call(node, "GET", f"/repositories/{repo}/refs/main/objects/ls?prefix={urllib.parse.quote(key)}")
        return 200 if c == 200 and any(o["path"] == key for o in json.loads(body)["results"]) else 404
    return call(node, "GET", f"/repositories/{repo}/refs/main/objects?path={urllib.parse.quote(key)}")[0]
repo = "r4-" + uuid.uuid4().hex[:8]
assert call(0, "POST", "/repositories", json.dumps({"name": repo, "storage_namespace": f"local://{repo}", "default_branch": "main"}).encode(), {"Content-Type": "application/json"})[0] == 201
acked, misses = [], []
for i in range(ITERS):
    key = f"u/{i}"
    if put(i % len(NODES), repo, key, b"x" * 200) not in (200, 201): continue
    older = acked[-3:]; keys = [key] + older; acked.append(key)
    stop, t_commit = threading.Event(), {}
    def reader(g):
        j = 0
        while not stop.is_set():
            k = keys[(g + j) % len(keys)]; n = (g + j) % len(NODES); j += 1
            t0 = time.time()
            if get(n, repo, k) == 404: misses.append((k == key, n, round((t0 - t_commit.get("s", t0)) * 1000), "commit_returned" in t_commit))
    ts = [threading.Thread(target=reader, args=(g,)) for g in range(READERS)]; [t.start() for t in ts]
    time.sleep(0.01); t_commit["s"] = time.time()
    call((i + 1) % len(NODES), "POST", f"/repositories/{repo}/branches/main/commits", b'{"message":"c"}', {"Content-Type": "application/json"})
    t_commit["commit_returned"] = time.time(); time.sleep(0.3); stop.set(); [t.join() for t in ts]
print(f"iterations: {len(acked)}; 404s on acknowledged, never-deleted keys: {len(misses)}  (new key: {sum(m[0] for m in misses)})")
post = [k for k in acked if get(0, repo, k) != 200]
print(f"after the run, acknowledged keys that are still unreadable: {len(post)} of {len(acked)} (0 means the misses were transient)")
print("first misses (is_new_key, node, ms_after_commit_start, commit_already_returned):", misses[:8])
