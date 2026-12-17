#!/usr/bin/env python3
"""lakeFS v1.88.0 (Postgres KV): a database error while preparing garbage-collection commits crashes the whole server.
Workers keep committing on many branches while GC prepare_commits runs repeatedly and the Postgres container is
killed and restarted. If the process dies with 'panic: ... nil pointer dereference ... SaveGarbageCollectionCommits'
the bug is reproduced. Env: LAKEFS=http://host:port, PGC=<postgres container>, SECS (default 120), LOG=<lakefs log file>."""
import base64, json, os, subprocess, threading, time, urllib.request, urllib.error, uuid
NODE, PGC, SECS, LOG = os.environ["LAKEFS"], os.environ["PGC"], int(os.environ.get("SECS", "120")), os.environ.get("LOG", "")
AUTH = "Basic " + base64.b64encode(b"AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY").decode()
def call(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(NODE + "/api/v1" + path, data=data, method=method, headers={"Authorization": AUTH, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=20) as r: return r.status, r.read().decode()
    except urllib.error.HTTPError as e: return e.code, e.read().decode()
    except Exception as e: return 0, str(e)
repo = "gc6-" + uuid.uuid4().hex[:6]
while call("POST", "/repositories", {"name": repo, "storage_namespace": f"local://{repo}", "default_branch": "main"})[0] != 201: time.sleep(1)
call("PUT", f"/repositories/{repo}/settings/gc_rules", {"default_retention_days": 7, "branches": []})
PRE = int(os.environ.get("PRE", "0"))   # pre-populate so a prepare run spends a while listing commits
def prefill(w):
    for i in range(PRE // 8):
        b = f"p{w}-{i}"
        if call("POST", f"/repositories/{repo}/branches", {"name": b, "source": "main"})[0] == 201:
            call("POST", f"/repositories/{repo}/branches/{b}/commits", {"message": "c", "allow_empty": True})
pt = [threading.Thread(target=prefill, args=(w,)) for w in range(8)]; [t.start() for t in pt]; [t.join() for t in pt]
stop = threading.Event()
def chaos():
    while not stop.is_set():
        time.sleep(0.3); subprocess.run(["docker", "kill", PGC], capture_output=True)
        time.sleep(0.25); subprocess.run(["docker", "start", PGC], capture_output=True); time.sleep(1.0)
def committer(w):
    i = 0
    while not stop.is_set():
        i += 1; b = f"w{w}-{i}"
        if call("POST", f"/repositories/{repo}/branches", {"name": b, "source": "main"})[0] == 201:
            call("POST", f"/repositories/{repo}/branches/{b}/commits", {"message": "c", "allow_empty": True})
def gc():
    while not stop.is_set(): call("POST", f"/repositories/{repo}/gc/prepare_commits/async"); time.sleep(0.05)
ts = [threading.Thread(target=chaos, daemon=True)] + [threading.Thread(target=committer, args=(w,), daemon=True) for w in range(12)] + [threading.Thread(target=gc, daemon=True) for _ in range(4)]
[t.start() for t in ts]
t_end, crashed = time.time() + SECS, False
while time.time() < t_end and not crashed:
    time.sleep(2)
    if LOG and "panic:" in open(LOG, errors="replace").read(): crashed = True
stop.set(); time.sleep(3); subprocess.run(["docker", "start", PGC], capture_output=True)
print("PANIC SEEN IN SERVER LOG" if crashed else "no panic seen")
if LOG and crashed:
    lines = open(LOG, errors="replace").read().splitlines()
    i = max(j for j, l in enumerate(lines) if l.startswith("panic:"))
    print("\n".join(lines[i:i + 8]))
