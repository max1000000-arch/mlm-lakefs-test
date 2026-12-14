from lib import *
import os, random
c=s3()
# --- T5 gateway/API consistency
repo=new_repo("gw")
keys=["a.txt","dir/b.txt","dir/sub/c.bin","sp ace/x y.txt","uni/é€.txt","plus+/p+q","empty","a/b/c/d/e/f","dir.txt","dir0","dir-/z"]
data={k:os.urandom(random.choice([0,1,100,5000,300000])) if k!="empty" else b"" for k in keys}
for k in keys[:6]: c.put_object(Bucket=repo,Key="main/"+k,Body=data[k])
for k in keys[6:]: put(repo,"main",k,data[k])
bad=[]
for k in keys:
    g=c.get_object(Bucket=repo,Key="main/"+k)["Body"].read(); a=get(repo,"main",k)
    if g!=data[k] or a!=data[k]: bad.append(k)
check("T5 S3-put/API-put readable identically via both",not bad,bad)
st=api("GET",f"/repositories/{repo}/refs/main/objects/stat",params={"path":"a.txt"}).json()
h=c.head_object(Bucket=repo,Key="main/a.txt")
check("T5 stat size == head size",st["size_bytes"]==h["ContentLength"],(st,h["ContentLength"]))
check("T5 stat checksum == md5 etag",h["ETag"].strip('"')==hashlib.md5(data["a.txt"]).hexdigest(),(h["ETag"],))
# listing parity (uncommitted, via branch) - S3 list vs API list
def s3list(prefix="",delim=None):
    keys=[];tok=None;cps=[]
    while True:
        kw=dict(Bucket=repo,Prefix="main/"+prefix,MaxKeys=3)
        if delim: kw["Delimiter"]=delim
        if tok: kw["ContinuationToken"]=tok
        r=c.list_objects_v2(**kw)
        keys+=[o["Key"][5:] for o in r.get("Contents",[])]; cps+=[p["Prefix"][5:] for p in r.get("CommonPrefixes",[])]
        if not r["IsTruncated"]: return keys,cps
        tok=r["NextContinuationToken"]
sk,_=s3list(); ak=[o["path"] for o in ls(repo,"main") if o["path_type"]=="object"]
check("T5 s3 flat listing (paged) == sorted keys == API listing",sk==sorted(keys)==ak,(sk,ak))
sk,cp=s3list("",'/'); 
ao=ls(repo,"main"); 
api_ls=[o["path"] for o in api("GET",f"/repositories/{repo}/refs/main/objects/ls",params={"prefix":"","delimiter":"/","amount":1000}).json()["results"]]
check("T5 delimiter listing parity",sorted(sk+cp)==sorted(api_ls),(sk,cp,api_ls))
# delete via S3 reflects in API; delete via API reflects in S3
c.delete_object(Bucket=repo,Key="main/a.txt"); rm(repo,"main","dir/b.txt")
check("T5 S3 delete -> API 404",get(repo,"main","a.txt") is None)
try: c.head_object(Bucket=repo,Key="main/dir/b.txt"); ok=False
except Exception: ok=True
check("T5 API delete -> S3 404",ok)
# commit then read through commit id both ways
cid=commit(repo,"main")
g=c.get_object(Bucket=repo,Key=f"{cid}/dir/sub/c.bin")["Body"].read()
check("T5 S3 read at commit id == API",g==data["dir/sub/c.bin"]==get(repo,cid,"dir/sub/c.bin"))
# copy
c.copy_object(Bucket=repo,Key="main/copy.bin",CopySource={"Bucket":repo,"Key":"main/dir/sub/c.bin"})
check("T5 S3 copy content",get(repo,"main","copy.bin")==data["dir/sub/c.bin"])
# multipart
parts=[os.urandom(5*1024*1024),os.urandom(5*1024*1024),os.urandom(1234)]
m=c.create_multipart_upload(Bucket=repo,Key="main/mp.bin")
ps=[{"PartNumber":i+1,"ETag":c.upload_part(Bucket=repo,Key="main/mp.bin",UploadId=m["UploadId"],PartNumber=i+1,Body=p)["ETag"]} for i,p in enumerate(parts)]
c.complete_multipart_upload(Bucket=repo,Key="main/mp.bin",UploadId=m["UploadId"],MultipartUpload={"Parts":ps})
check("T5 multipart content/size",get(repo,"main","mp.bin")==b"".join(parts))
# range read
rr=c.get_object(Bucket=repo,Key="main/mp.bin",Range="bytes=100-199")["Body"].read()
check("T5 range read",rr==b"".join(parts)[100:200])
# overwrite via other path, S3 sees latest
put(repo,"main","mp.bin","tiny"); check("T5 overwrite visible via S3",c.get_object(Bucket=repo,Key="main/mp.bin")["Body"].read()==b"tiny")
# delete_objects bulk
c.delete_objects(Bucket=repo,Delete={"Objects":[{"Key":"main/copy.bin"},{"Key":"main/dir.txt"}]})
check("T5 bulk delete",get(repo,"main","copy.bin") is None and get(repo,"main","dir.txt") is None)
# prefix 'dir' key vs 'dir/' ordering: lexicographic
keys2=[o["path"] for o in ls(repo,"main")]
check("T5 API listing sorted bytewise",keys2==sorted(keys2,key=lambda s:s.encode()),keys2)
print("FINDINGS:",FINDINGS)
