import requests, boto3, hashlib, uuid, json, threading, time
from botocore.config import Config
URL="http://localhost:8000"
AK="AKIAIOSFODNN7EXAMPLE"; SK="wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
S=requests.Session(); S.auth=(AK,SK)
def api(m,p,ok=(200,201,204),**kw):
    r=S.request(m,URL+"/api/v1"+p,**kw)
    if ok and r.status_code not in ok: raise RuntimeError(f"{m} {p} -> {r.status_code} {r.text[:200]}")
    return r
def s3():
    return boto3.client("s3",endpoint_url=URL,aws_access_key_id=AK,aws_secret_access_key=SK,region_name="us-east-1",
        config=Config(s3={"addressing_style":"path"},retries={"max_attempts":1}))
def new_repo(prefix="t"):
    n=f"{prefix}-{uuid.uuid4().hex[:8]}"
    api("POST","/repositories",json={"name":n,"storage_namespace":f"local://{n}","default_branch":"main"})
    return n
def branch(repo,name,src="main"): api("POST",f"/repositories/{repo}/branches",json={"name":name,"source":src})
def put(repo,br,path,data):
    if isinstance(data,str): data=data.encode()
    return api("POST",f"/repositories/{repo}/branches/{br}/objects",params={"path":path},files={"content":("f",data)}).json()
def get(repo,ref,path):
    r=api("GET",f"/repositories/{repo}/refs/{ref}/objects",params={"path":path},ok=None)
    return r.content if r.status_code==200 else None
def rm(repo,br,path): api("DELETE",f"/repositories/{repo}/branches/{br}/objects",params={"path":path})
def commit(repo,br,msg="c",**kw):
    return api("POST",f"/repositories/{repo}/branches/{br}/commits",json={"message":msg},**kw).json()["id"]
def merge(repo,src,dst,ok=(200,),**body):
    return api("POST",f"/repositories/{repo}/refs/{src}/merge/{dst}",json=body or {},ok=ok)
def ls(repo,ref,prefix=""):
    out=[];after=""
    while True:
        d=api("GET",f"/repositories/{repo}/refs/{ref}/objects/ls",params={"prefix":prefix,"after":after,"amount":1000}).json()
        out+=d["results"]
        if not d["pagination"]["has_more"]: return out
        after=d["pagination"]["next_offset"]
def snapshot(repo,ref): return {o["path"]:o["checksum"] for o in ls(repo,ref) if o["path_type"]=="object"}
def content_snapshot(repo,ref): return {k:get(repo,ref,k) for k in snapshot(repo,ref)}
FINDINGS=[]
def check(name,cond,detail=""):
    print(("PASS " if cond else "FAIL ")+name+("" if cond else "  :: "+str(detail)[:600]),flush=True)
    if not cond: FINDINGS.append((name,detail))
