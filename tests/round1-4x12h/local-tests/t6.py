from lib import *
import random
# C8: read-your-writes / delete visibility while commits race
for trial in range(3):
    repo=new_repo("c8"); stop=False; viol=[]
    def committer():
        while not stop: api("POST",f"/repositories/{repo}/branches/main/commits",json={"message":"c"},ok=None)
    cs=[threading.Thread(target=committer) for _ in range(3)]; [t.start() for t in cs]
    def worker(w):
        for i in range(40):
            k=f"w{w}/k{i%5}"; v=uuid.uuid4().hex.encode()
            r=api("POST",f"/repositories/{repo}/branches/main/objects",params={"path":k},files={"content":("f",v)},ok=None)
            if r.status_code not in (200,201): continue
            g=get(repo,"main",k)
            if g!=v: viol.append(("ryw",k,g,v))
            if i%3==0:
                r=api("DELETE",f"/repositories/{repo}/branches/main/objects",params={"path":k},ok=None)
                if r.status_code in (200,204):
                    g=get(repo,"main",k)
                    if g is not None: viol.append(("del",k,g))
    ws=[threading.Thread(target=worker,args=(w,)) for w in range(4)];[t.start() for t in ws];[t.join() for t in ws]; stop=True;[t.join() for t in cs]
    check(f"C8.{trial} read-your-writes & deletes under concurrent commits",not viol,viol[:4])
# T7: reset / revert / cherry-pick / diff
repo=new_repo("rv"); put(repo,"main","a","1"); c1=commit(repo,"main")
put(repo,"main","b","2"); put(repo,"main","a","1b"); c2=commit(repo,"main")
rm(repo,"main","a"); put(repo,"main","c","3"); c3=commit(repo,"main")
d=api("GET",f"/repositories/{repo}/refs/{c1}/diff/{c3}").json()["results"]
exp={("a","removed"),("b","added"),("c","added")}; check("T7 two-dot diff c1..c3",{(x["path"],x["type"]) for x in d}==exp,d)
api("POST",f"/repositories/{repo}/branches/main/revert",json={"ref":c3,"parent_number":1})
check("T7 revert c3 restores a=1b, removes c",get(repo,"main","a")==b"1b" and get(repo,"main","c") is None and get(repo,"main","b")==b"2",snapshot(repo,"main@"))
branch(repo,"cp",c1); api("POST",f"/repositories/{repo}/branches/cp/cherry-pick",json={"ref":c2,"parent_number":1})
check("T7 cherry-pick c2 onto c1",get(repo,"cp","a")==b"1b" and get(repo,"cp","b")==b"2")
put(repo,"cp","junk","j"); api("PUT",f"/repositories/{repo}/branches/cp",json={"type":"reset"}) if False else api("PUT",f"/repositories/{repo}/branches/cp",json={"type":"reset"},ok=None)
check("T7 reset discards uncommitted",get(repo,"cp","junk") is None and get(repo,"cp","a")==b"1b")
api("PUT",f"/repositories/{repo}/branches/cp",json={"type":"hard_reset","ref":c1},ok=None) if False else None
# merge into dirty dest must be refused
branch(repo,"s2"); put(repo,"s2","n","n"); commit(repo,"s2"); put(repo,"main","dirty","d")
r=merge(repo,"s2","main",ok=None)
check("T7 merge into dirty branch refused (docs: dest must have no uncommitted) or preserves dirty",r.status_code!=200 or get(repo,"main","dirty")==b"d",(r.status_code,r.text[:150]))
# merge result parents & content
check("T7 dirty data kept after merge attempt",get(repo,"main","dirty")==b"d")
# diff after merge equals expected, merge commit has 2 parents
repo=new_repo("mc"); put(repo,"main","x","1"); commit(repo,"main"); branch(repo,"f"); put(repo,"f","y","2"); commit(repo,"f"); put(repo,"main","z","3"); commit(repo,"main")
mid=merge(repo,"f","main").json()["reference"]
cm=api("GET",f"/repositories/{repo}/commits/{mid}").json()
check("T7 merge commit has 2 parents",len(cm["parents"])==2,cm)
check("T7 merged tree = union",set(snapshot(repo,"main@"))=={"x","y","z"})
# same-content-different-key and empty-prefix edge: object at 'a' and 'a/b'
repo=new_repo("pf"); put(repo,"main","a","1"); put(repo,"main","a/b","2"); commit(repo,"main")
check("T7 key 'a' and 'a/b' coexist",get(repo,"main@" if False else "main","a")==b"1" and get(repo,"main","a/b")==b"2")
# merge file<->dir: branch1 turns a into dir, branch2 modifies a
branch(repo,"p"); rm(repo,"p","a"); commit(repo,"p"); put(repo,"main","a","1mod"); commit(repo,"main")
r=merge(repo,"p","main",ok=None); check("T7 delete-vs-modify -> conflict",r.status_code==409,(r.status_code,r.text[:100]))
print(FINDINGS)
