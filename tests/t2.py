from lib import *
import itertools
# --- T4: merge conflict table. states: base/src/dst in {A,B,C,X}
rows=[("A","A","A"),("A","B","B"),("A","B","C"),("A","A","B"),("A","B","A"),("A","X","X"),("A","B","X"),("A","X","B"),("A","A","X"),("A","X","A"),
      ("X","A","X"),("X","X","A"),("X","A","A"),("X","A","B")]  # last 4: added cases
def expect(b,s,d):
    if s==d: return ("ok",s)
    if b==s: return ("ok",d)
    if b==d: return ("ok",s)
    return ("conflict",None)
for b,s,d in rows:
  for direction in (0,):
    repo=new_repo("mrg")
    if b!="X": put(repo,"main","k",b)
    put(repo,"main","anchor","x"); commit(repo,"main","base")
    branch(repo,"src");
    for br,v in (("src",s),("main",d)):
        if v=="X":
            if b!="X": rm(repo,br,"k")
        elif v!=b: put(repo,br,"k",v)
        elif b!="X": put(repo,br,"k",v+"")  # rewrite same
    for br in ("src","main"):
        try: commit(repo,br)
        except RuntimeError as e:
            if "no changes" not in str(e).lower() and "409" not in str(e) and "400" not in str(e): raise
    r=merge(repo,"src","main",ok=(200,409,400))
    got="conflict" if r.status_code==409 else "ok"
    if r.status_code==400 and "no changes" not in r.text: got="err"
    after=get(repo,"main","k")
    e=expect(b,s,d)
    exp_content=None if e[1]=="X" else (e[1].encode() if e[1] else None)
    okc = got==e[0] and (got=="conflict" or after==exp_content)
    check(f"T4 merge base={b} src={s} dst={d} -> {e[0]}",okc,(got,after,r.status_code,r.text[:200]))
