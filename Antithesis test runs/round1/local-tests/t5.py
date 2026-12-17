from lib import *
import random
def codes(rs): 
    from collections import Counter; return dict(Counter(rs))
# C3: concurrent merges of disjoint branches into main
for trial in range(3):
    repo=new_repo("c3"); put(repo,"main","base","b"); commit(repo,"main")
    N=8
    for i in range(N):
        branch(repo,f"b{i}"); 
        for j in range(5): put(repo,f"b{i}",f"b{i}/f{j}",f"{i}-{j}")
        commit(repo,f"b{i}")
    res={}
    def m(i): 
        r=api("POST",f"/repositories/{repo}/refs/b{i}/merge/main",json={},ok=None); res[i]=(r.status_code,r.text[:120])
    ts=[threading.Thread(target=m,args=(i,)) for i in range(N)];[t.start() for t in ts];[t.join() for t in ts]
    head=snapshot(repo,"main")
    okm=[i for i,(c,_) in res.items() if c==200]
    lost=[i for i in okm for j in range(5) if f"b{i}/f{j}" not in head]
    check(f"C3.{trial} merged branches fully present ({codes([c for c,_ in res.values()])})",not lost,lost)
    partial=[i for i in range(N) if i not in okm and any(f"b{i}/f{j}" in head for j in range(5))]
    check(f"C3.{trial} failed merges leave nothing behind",not partial,(partial,res))
    odd=[v for v in res.values() if v[0] not in (200,409,429)]
    check(f"C3.{trial} merge failure codes sane (retriable, not 500)",not odd,odd[:3])
    # retry the failed ones sequentially -> all must land
    for i in range(N):
        if i not in okm: merge(repo,f"b{i}","main")
    head=snapshot(repo,"main"); check(f"C3.{trial} after retries all data present",all(f"b{i}/f{j}" in head for i in range(N) for j in range(5)))
# C4: concurrent conflicting merges: same key, different content
for trial in range(3):
    repo=new_repo("c4"); put(repo,"main","k","base"); commit(repo,"main")
    N=6
    for i in range(N): branch(repo,f"b{i}"); put(repo,f"b{i}","k",f"v{i}"); put(repo,f"b{i}",f"own{i}","x"); commit(repo,f"b{i}")
    res={}
    def m(i): r=api("POST",f"/repositories/{repo}/refs/b{i}/merge/main",json={},ok=None); res[i]=(r.status_code,r.text[:120])
    ts=[threading.Thread(target=m,args=(i,)) for i in range(N)];[t.start() for t in ts];[t.join() for t in ts]
    winners=[i for i,(c,_) in res.items() if c==200]
    check(f"C4.{trial} exactly one conflicting merge wins ({codes([c for c,_ in res.values()])})",len(winners)==1,res)
    if winners: 
        check(f"C4.{trial} k == winner value",get(repo,"main","k")==f"v{winners[0]}".encode())
        check(f"C4.{trial} losers' other files absent",all(get(repo,"main",f"own{i}") is None for i in range(N) if i!=winners[0]))
# C6: concurrent branch create same name
repo=new_repo("c6"); res=[]
def mk(): res.append(api("POST",f"/repositories/{repo}/branches",json={"name":"dup","source":"main"},ok=None).status_code)
ts=[threading.Thread(target=mk) for _ in range(8)];[t.start() for t in ts];[t.join() for t in ts]
check(f"C6 concurrent same-name branch create: one winner {codes(res)}",res.count(201)==1 and all(c in (201,409) for c in res))
# C7: concurrent commit + merge into same branch with writes; check no acked write lost
for trial in range(3):
    repo=new_repo("c7"); put(repo,"main","base","b"); commit(repo,"main"); acked={}; stop=False; errs=[]
    branch(repo,"s")
    def writer(w):
        for i in range(40):
            k=f"w{w}/{i}"; r=api("POST",f"/repositories/{repo}/branches/main/objects",params={"path":k},files={"content":("f",b"v")},ok=None)
            if r.status_code in (200,201): acked[k]=1
    def merger():
        n=0
        while not stop:
            n+=1; put(repo,"s",f"m/{n}","x"); 
            r=api("POST",f"/repositories/{repo}/branches/s/commits",json={"message":"s"},ok=None)
            r=api("POST",f"/repositories/{repo}/refs/s/merge/main",json={},ok=None)
            if r.status_code==200: acked[f"m/{n}"]=1
            elif r.status_code not in (400,409,429): errs.append((r.status_code,r.text[:100]))
    def committer():
        while not stop:
            r=api("POST",f"/repositories/{repo}/branches/main/commits",json={"message":"c"},ok=None)
    ws=[threading.Thread(target=writer,args=(w,)) for w in range(4)]; bg=[threading.Thread(target=merger),threading.Thread(target=committer)]
    [t.start() for t in ws+bg];[t.join() for t in ws];stop=True;[t.join() for t in bg]
    try: commit(repo,"main","final")
    except RuntimeError: pass
    head=snapshot(repo,"main@"); lost=[k for k in acked if k not in head]
    check(f"C7.{trial} acked writes/merges survive concurrent merge+commit",not lost,lost[:5])
    check(f"C7.{trial} merge errors sane",not errs,errs[:3])
