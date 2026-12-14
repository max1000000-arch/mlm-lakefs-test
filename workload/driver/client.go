package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

const (
	accessKey  = "AKIAIOSFODNN7EXAMPLE"
	secretKey  = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	reqTimeout = 10 * time.Second
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type resp struct {
	code   int
	body   []byte
	header http.Header
	err    error
}

// ok reports a completed request with a 2xx status.
func (r resp) ok() bool { return r.err == nil && r.code >= 200 && r.code < 300 }

// answered reports that the server answered with a non-5xx status.
func (r resp) answered() bool { return r.err == nil && r.code < 500 }

type client struct {
	urls []string
	hc   *http.Client
	s3   []*minio.Client
}

func newClient(urls []string) *client {
	c := &client{urls: urls, hc: &http.Client{Timeout: reqTimeout, Transport: &http.Transport{MaxIdleConnsPerHost: 4, DisableKeepAlives: true}}}
	for _, u := range urls {
		pu, _ := url.Parse(u)
		mc, err := minio.New(pu.Host, &minio.Options{
			Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Region: "us-east-1",
			BucketLookup: minio.BucketLookupPath,
		})
		if err != nil {
			panic(err)
		}
		c.s3 = append(c.s3, mc)
	}
	return c
}

func (c *client) nodes() int { return len(c.urls) }

func (c *client) do(node int, method, path string, q url.Values, body []byte, ctype string) resp {
	u := c.urls[node] + "/api/v1" + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequest(method, u, bytes.NewReader(body))
	if err != nil {
		return resp{err: err}
	}
	req.SetBasicAuth(accessKey, secretKey)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	r, err := c.hc.Do(req)
	if err != nil {
		return resp{err: err}
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	return resp{code: r.StatusCode, body: b, header: r.Header, err: err}
}

func (c *client) json(node int, method, path string, v any) resp {
	b, _ := json.Marshal(v)
	return c.do(node, method, path, nil, b, "application/json")
}

func ref(s string) string { return url.PathEscape(s) }

func (c *client) createRepo(node int, name string) resp {
	return c.json(node, "POST", "/repositories", map[string]any{
		"name": name, "storage_namespace": "local://" + name, "default_branch": "main"})
}

func (c *client) createBranch(node int, repo, name, source string) resp {
	return c.json(node, "POST", "/repositories/"+repo+"/branches", map[string]any{"name": name, "source": source})
}

func (c *client) deleteBranch(node int, repo, name string) resp {
	return c.do(node, "DELETE", "/repositories/"+repo+"/branches/"+ref(name), nil, nil, "")
}

func (c *client) commit(node int, repo, br string) resp {
	return c.json(node, "POST", "/repositories/"+repo+"/branches/"+ref(br)+"/commits", map[string]any{"message": "c"})
}

func (c *client) merge(node int, repo, src, dst string) resp {
	return c.json(node, "POST", "/repositories/"+repo+"/refs/"+ref(src)+"/merge/"+ref(dst), map[string]any{})
}

func (c *client) putAPI(node int, repo, br, path string, data []byte) resp {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, _ := w.CreateFormFile("content", "f")
	fw.Write(data)
	w.Close()
	return c.do(node, "POST", "/repositories/"+repo+"/branches/"+ref(br)+"/objects", url.Values{"path": {path}}, buf.Bytes(), w.FormDataContentType())
}

func (c *client) getAPI(node int, repo, rf, path string) resp {
	return c.do(node, "GET", "/repositories/"+repo+"/refs/"+ref(rf)+"/objects", url.Values{"path": {path}}, nil, "")
}

func (c *client) delAPI(node int, repo, br, path string) resp {
	return c.do(node, "DELETE", "/repositories/"+repo+"/branches/"+ref(br)+"/objects", url.Values{"path": {path}}, nil, "")
}

func (c *client) putS3(node int, repo, br, path string, data []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	_, err := c.s3[node].PutObject(ctx, repo, br+"/"+path, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{})
	return err
}

// getS3 reads through the S3 gateway with ONE presigned HTTP GET (minio's Object reader issues several
// ranged requests, which would not be a single consistent read). Returns (data, etag, found, err).
func (c *client) getS3(node int, repo, rf, path string) ([]byte, string, bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	u, err := c.s3[node].PresignedGetObject(ctx, repo, rf+"/"+path, time.Minute, nil)
	if err != nil {
		return nil, "", false, err
	}
	req, _ := http.NewRequestWithContext(ctx, "GET", u.String(), nil)
	r, err := c.hc.Do(req)
	if err != nil {
		return nil, "", false, err
	}
	defer r.Body.Close()
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, "", false, err
	}
	switch r.StatusCode {
	case 200:
		return b, strings.Trim(r.Header.Get("ETag"), `"`), true, nil
	case 404:
		return nil, "", false, nil
	}
	return nil, "", false, fmt.Errorf("s3 get: %d", r.StatusCode)
}

func (c *client) delS3(node int, repo, br, path string) error {
	ctx, cancel := context.WithTimeout(context.Background(), reqTimeout)
	defer cancel()
	return c.s3[node].RemoveObject(ctx, repo, br+"/"+path, minio.RemoveObjectOptions{})
}

// listS3 returns path->etag of objects under prefix at ref.
func (c *client) listS3(node int, repo, rf, prefix string) (map[string]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*reqTimeout)
	defer cancel()
	out := map[string]string{}
	for o := range c.s3[node].ListObjects(ctx, repo, minio.ListObjectsOptions{Prefix: rf + "/" + prefix, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		out[strings.TrimPrefix(o.Key, rf+"/")] = strings.Trim(o.ETag, `"`)
	}
	return out, nil
}

// listAPI returns path->checksum of objects under prefix at ref.
func (c *client) listAPI(node int, repo, rf, prefix string) (map[string]string, error) {
	out := map[string]string{}
	after := ""
	for {
		r := c.do(node, "GET", "/repositories/"+repo+"/refs/"+ref(rf)+"/objects/ls",
			url.Values{"prefix": {prefix}, "after": {after}, "amount": {"1000"}}, nil, "")
		if !r.ok() {
			return nil, fmt.Errorf("list %s: %d %v %.100s", rf, r.code, r.err, r.body)
		}
		var d struct {
			Results []struct {
				Path     string `json:"path"`
				Type     string `json:"path_type"`
				Checksum string `json:"checksum"`
			} `json:"results"`
			Pagination struct {
				HasMore    bool   `json:"has_more"`
				NextOffset string `json:"next_offset"`
			} `json:"pagination"`
		}
		if err := json.Unmarshal(r.body, &d); err != nil {
			return nil, err
		}
		for _, o := range d.Results {
			if o.Type == "object" {
				out[o.Path] = o.Checksum
			}
		}
		if !d.Pagination.HasMore {
			return out, nil
		}
		after = d.Pagination.NextOffset
	}
}

func (c *client) headID(node int, repo, br string) (string, error) {
	r := c.do(node, "GET", "/repositories/"+repo+"/branches/"+ref(br), nil, nil, "")
	if !r.ok() {
		return "", fmt.Errorf("get branch: %d %v", r.code, r.err)
	}
	var d struct {
		CommitID string `json:"commit_id"`
	}
	json.Unmarshal(r.body, &d)
	return d.CommitID, nil
}

func jsonField(b []byte, field string) string {
	var d map[string]any
	if json.Unmarshal(b, &d) != nil {
		return ""
	}
	s, _ := d[field].(string)
	return s
}

// ---- self-describing content ----

func mkval(origin, key string, seq int64, n int) []byte {
	pad := make([]byte, n)
	for i := range pad {
		pad[i] = byte('a' + (int(seq)+i*7)%26)
	}
	sum := sha256.Sum256(pad)
	return append([]byte(fmt.Sprintf("%s|%s|%d|%d|%s\n", origin, key, seq, n, hex.EncodeToString(sum[:8]))), pad...)
}

// parseval verifies integrity and returns origin and key.
func parseval(b []byte) (origin, key string, ok bool) {
	i := bytes.IndexByte(b, '\n')
	if i < 0 {
		return
	}
	f := strings.Split(string(b[:i]), "|")
	if len(f) != 5 {
		return
	}
	n, err := strconv.Atoi(f[3])
	pad := b[i+1:]
	if err != nil || n != len(pad) {
		return
	}
	sum := sha256.Sum256(pad)
	if hex.EncodeToString(sum[:8]) != f[4] {
		return
	}
	return f[0], f[1], true
}

func md5hex(b []byte) string { s := md5.Sum(b); return hex.EncodeToString(s[:]) }

func keysOf(m map[string]string) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	sort.Strings(k)
	return k
}

func sameMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
