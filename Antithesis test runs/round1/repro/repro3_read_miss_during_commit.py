#!/usr/bin/env python3
"""lakeFS v1.88.0: an acknowledged write transiently reads as 404 while a commit on the same branch completes.
Graveler.Get snapshots the branch once, then reads staging -> sealed tokens -> the OLD commit. If the commit finishes
(and drops the sealed token) in between, the key is in none of them.
Usage: LAKEFS=http://localhost:8765 python3 repro3_read_miss_during_commit.py   (default creds below)"""
import base64, json, os, threading, time, urllib.request, urllib.error, urllib.parse, uuid
LS = os.environ.get("LAKEFS", "http://localhost:8765").split(",")  # nodes used for writes and commits (comma separated)
RS = os.environ.get("LAKEFS_READ", os.environ.get("LAKEFS", "http://localhost:8765")).split(",")  # nodes used for reads
import itertools, random
L = None
AUTH = "Basic " + base64.b64encode(b"AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY").decode()
def call(method, path, body=None, headers=None, nodes=None):
    h = {"Authorization": AUTH, **(headers or {})}
    req = urllib.request.Request(random.choice(nodes or LS) + "/api/v1" + path, data=body, method=method, headers=h)
    try:
        with urllib.request.urlopen(req, timeout=30) as r: return r.status, r.read()
    except urllib.error.HTTPError as e: return e.code, e.read()
def put(repo, key, data):
    b = uuid.uuid4().hex; body = (f"--{b}\r\nContent-Disposition: form-data; name=\"content\"; filename=\"f\"\r\n\r\n").encode() + data + f"\r\n--{b}--\r\n".encode()
    return call("POST", f"/repositories/{repo}/branches/main/objects?path={urllib.parse.quote(key)}", body, {"Content-Type": f"multipart/form-data; boundary={b}"})
repo = "rm-" + uuid.uuid4().hex[:8]
call("POST", "/repositories", json.dumps({"name": repo, "storage_namespace": f"local://{repo}", "default_branch": "main"}).encode(), {"Content-Type": "application/json"})
acked, stop, misses = [], False, []
def writer():
    i = 0
    while not stop:
        k = f"k/{i}"
        if put(repo, k, b"x" * 50)[0] in (200, 201): acked.append(k)
        i += 1
def committer():
    while not stop: call("POST", f"/repositories/{repo}/branches/main/commits", b'{"message":"c"}', {"Content-Type": "application/json"})
def reader():
    while not stop:
        n = len(acked)
        for k in acked[max(0, n - int(os.environ.get('WINDOW', '40'))):n]:          # keys already acknowledged (never deleted or overwritten)
            c, _ = call("GET", f"/repositories/{repo}/refs/main/objects?path={urllib.parse.quote(k)}", nodes=RS)
            if c == 404: misses.append(k)
ts = [threading.Thread(target=f) for f in [writer] + [committer] * int(os.environ.get('COMMITTERS', '2')) + [reader] * int(os.environ.get('READERS', '6'))]
[t.start() for t in ts]; time.sleep(int(os.environ.get("SECS", "90"))); stop = True; [t.join() for t in ts]
print(f"acknowledged writes: {len(acked)}; reads of an acknowledged, never-deleted key that returned 404: {len(misses)}")
print("sample:", misses[:5])
