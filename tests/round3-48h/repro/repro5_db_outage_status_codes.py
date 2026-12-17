#!/usr/bin/env python3
"""lakeFS v1.88.0 on a Postgres KV: while the database is killed and restarted, requests made with VALID credentials
get 4xx answers (401 "error authenticating request", 404 "commit not found") instead of a 5xx.
Env: LAKEFS=http://host:port (one node), PGC=<name of the Postgres container to kill/start>, SECS (default 60).
Prints a table of (operation, status, message) for every response that is neither 2xx nor 5xx, plus the 5xx count."""
import base64, collections, json, os, subprocess, threading, time, urllib.request, urllib.error, uuid
NODE, PGC, SECS = os.environ["LAKEFS"], os.environ["PGC"], int(os.environ.get("SECS", "60"))
AUTH = "Basic " + base64.b64encode(b"AKIAIOSFODNN7EXAMPLE:wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY").decode()
def call(method, path, body=None):
    data = json.dumps(body).encode() if body is not None else None
    req = urllib.request.Request(NODE + "/api/v1" + path, data=data, method=method,
                                 headers={"Authorization": AUTH, "Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(req, timeout=30) as r: return r.status, r.read().decode()
    except urllib.error.HTTPError as e: return e.code, e.read().decode()
    except Exception as e: return 0, str(e)
def call_put(repo, br, key):   # stage one small object through the API
    import urllib.parse
    bd = uuid.uuid4().hex
    body = (f"--{bd}\r\nContent-Disposition: form-data; name=\"content\"; filename=\"f\"\r\n\r\nhello\r\n--{bd}--\r\n").encode()
    req = urllib.request.Request(NODE + f"/api/v1/repositories/{repo}/branches/{br}/objects?path=" + urllib.parse.quote(key), data=body, method="POST",
                                 headers={"Authorization": AUTH, "Content-Type": f"multipart/form-data; boundary={bd}"})
    try:
        with urllib.request.urlopen(req, timeout=30) as r: return r.status, r.read().decode()
    except urllib.error.HTTPError as e: return e.code, e.read().decode()
    except Exception as e: return 0, str(e)
bad, fivexx, ok = collections.Counter(), 0, 0
def rec(op, res):
    global fivexx, ok
    code, body = res
    if 200 <= code < 300: ok += 1
    elif code >= 500 or code == 0: fivexx += 1
    else:
        try: msg = json.loads(body).get("message", "")
        except Exception: msg = body[:80]
        bad[(op, code, msg)] += 1
    return res
stop = threading.Event()
def chaos():   # kill the database, leave it down briefly, start it again
    while not stop.is_set():
        time.sleep(1.2)
        subprocess.run(["docker", "kill", PGC], capture_output=True)
        time.sleep(0.8)
        subprocess.run(["docker", "start", PGC], capture_output=True)
        time.sleep(2.5)
repo = "r5-" + uuid.uuid4().hex[:8]
while call("POST", "/repositories", {"name": repo, "storage_namespace": f"local://{repo}", "default_branch": "main"})[0] != 201: time.sleep(1)
threading.Thread(target=chaos, daemon=True).start()
t_end, i = time.time() + SECS, 0
def good(res): return 200 <= res[0] < 300
while time.time() < t_end:
    i += 1; b = f"b{i}"
    # every step runs only after the previous one SUCCEEDED, so a 4xx below is never explained by an earlier failure
    if not good(rec("create branch", call("POST", f"/repositories/{repo}/branches", {"name": b, "source": "main"}))): continue
    if not good(rec("stage object", call_put(repo, b, f"k/{i}"))): continue
    c = rec("commit", call("POST", f"/repositories/{repo}/branches/{b}/commits", {"message": "c"}))
    if c[0] != 201: continue
    cid = json.loads(c[1])["id"]
    rec("get commit (just created)", call("GET", f"/repositories/{repo}/commits/{cid}"))
    cp = rec("cherry-pick (just created commit)", call("POST", f"/repositories/{repo}/branches/main/cherry-pick", {"ref": cid}))
    if cp[0] == 404:   # evidence: does the commit exist once the database is back?
        for _ in range(30):
            time.sleep(1); g = call("GET", f"/repositories/{repo}/commits/{cid}")
            if g[0] in (200, 404): break
        print(f"EVIDENCE cherry-pick of {cid[:12]} (commit returned 201) -> 404; a later GET of that commit -> {g[0]}", flush=True)
    rec("get repository", call("GET", f"/repositories/{repo}"))
stop.set(); time.sleep(4)
subprocess.run(["docker", "start", PGC], capture_output=True)
print(f"requests with 2xx: {ok}; with 5xx or connection error: {fivexx}; with other 4xx: {sum(bad.values())}")
for (op, code, msg), n in bad.most_common(): print(f"  {n:5d}  {op:34s} {code}  {msg}")
