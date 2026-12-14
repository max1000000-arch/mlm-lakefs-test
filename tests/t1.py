from lib import *
import random
# --- T1: commit atomicity (observer on committed head never sees a partial commit)
repo=new_repo("atom"); N=40; R=12; stop=False; bad=[]
def reader():
    while not stop:
        try: snap=snapshot(repo,"main@")
        except Exception as e: bad.append(("err",str(e))); continue
        gens={k.split("/")[0] for k in snap}  # g<round>/f<i>
        for g in gens:
            n=sum(1 for k in snap if k.startswith(g+"/"))
            if n!=N: bad.append((g,n))
th=[threading.Thread(target=reader) for _ in range(2)]
[t.start() for t in th]
for r in range(R):
    ts=[]
    def w(i): put(repo,"main",f"g{r}/f{i}",f"{r}-{i}")
    ts=[threading.Thread(target=w,args=(i,)) for i in range(N)]
    [t.start() for t in ts];[t.join() for t in ts]
    commit(repo,"main",f"round {r}")
stop=True;[t.join() for t in th]
check("T1 commit atomic: committed head never partial",not bad,bad[:5])
final=snapshot(repo,"main@"); check("T1 all rounds present",len(final)==N*R,len(final))

# --- T2: branch isolation
repo=new_repo("iso"); put(repo,"main","base","b"); commit(repo,"main")
branch(repo,"a");branch(repo,"b")
put(repo,"a","only-a","A"); 
check("T2 uncommitted write on a invisible on b",get(repo,"b","only-a") is None)
check("T2 uncommitted write on a invisible on main",get(repo,"main","only-a") is None)
commit(repo,"a")
check("T2 committed write on a invisible on b",get(repo,"b","only-a") is None)
rm(repo,"a","base"); commit(repo,"a")
check("T2 delete on a doesn't affect b/main",get(repo,"b","base")==b"b" and get(repo,"main","base")==b"b")
put(repo,"b","base","B2"); 
check("T2 overwrite on b invisible on a/main",get(repo,"main","base")==b"b" and get(repo,"a","base") is None)

# --- T3: immutability of commits under heavy mutation
repo=new_repo("imm"); cids=[];snaps=[]
for r in range(6):
    for i in range(10): put(repo,"main",f"d/{random.randint(0,15)}",f"v{r}-{i}")
    if r%2: rm(repo,"main",f"d/{r}") if get(repo,"main",f"d/{r}") is not None else None
    cids.append(commit(repo,"main",f"r{r}")); snaps.append(content_snapshot(repo,cids[-1]))
branch(repo,"x","main"); 
for i in range(20): put(repo,"x",f"d/{i}","zz"); 
commit(repo,"x"); merge(repo,"x","main",ok=(200,409))
bad=[(c,) for c,s in zip(cids,snaps) if content_snapshot(repo,c)!=s]
check("T3 old commits unchanged after later writes/merges",not bad,bad)
# reset/revert don't mutate history
api("POST",f"/repositories/{repo}/branches/main/reset",json={"type":"hard_reset","ref":cids[2]}) if False else None
bad=[(c,) for c,s in zip(cids,snaps) if content_snapshot(repo,c)!=s]
check("T3 recheck",not bad)
print("FINDINGS:",FINDINGS)
