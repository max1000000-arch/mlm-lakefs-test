from lib import *
import random, sys
# C1: concurrent writers + concurrent committers on one branch; no acked write may be lost
for trial in range(4):
    repo=new_repo("c1"); acked={}; lock=threading.Lock(); stop=False; cerr=[]; commits=[]
    def writer(w):
        for i in range(60):
            k=f"w{w}/k{i}"; v=f"{w}-{i}-{uuid.uuid4().hex}"
            r=api("POST",f"/repositories/{repo}/branches/main/objects",params={"path":k},files={"content":("f",v.encode())},ok=None)
            if r.status_code in (200,201):
                with lock: acked[k]=v
    def committer():
        while not stop:
            r=api("POST",f"/repositories/{repo}/branches/main/commits",json={"message":"c"},ok=None)
            if r.status_code==201: commits.append(r.json()["id"])
            elif r.status_code not in (400,409,429,500): cerr.append((r.status_code,r.text[:150]))
            elif r.status_code==500: cerr.append((500,r.text[:150]))
    ws=[threading.Thread(target=writer,args=(w,)) for w in range(6)]; cs=[threading.Thread(target=committer) for _ in range(3)]
    [t.start() for t in ws+cs]; [t.join() for t in ws]; stop=True; [t.join() for t in cs]
    try: commit(repo,"main","final")
    except RuntimeError as e: pass
    head=content_snapshot(repo,"main@")
    lost=[k for k,v in acked.items() if head.get(k)!=v.encode()]
    check(f"C1.{trial} no acked write lost across concurrent commits ({len(commits)} commits)",not lost,lost[:5])
    check(f"C1.{trial} no unexpected commit errors",not cerr,cerr[:3])
    # also, uncommitted leftover?
    d=api("GET",f"/repositories/{repo}/branches/main/diff").json()["results"]
    check(f"C1.{trial} no leftover uncommitted",not d,d[:3])
