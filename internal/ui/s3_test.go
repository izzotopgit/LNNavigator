package ui

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// fakeS3Server is a thread-safe in-memory S3 REST server over loopback
// HTTP that validates AWS SigV4 Authorization headers and supports
// ListBuckets, Create/DeleteBucket, ListObjectsV2 (with delimiter +
// pagination), Head/Get/Put/Copy/DeleteObject, and Multipart Upload.
type fakeS3Server struct {
	mu          sync.Mutex
	accessKey   string
	secretKey   string
	region      string
	allowAnon   bool
	maxPageKeys int
	buckets     map[string]map[string]*fakeS3Obj
	uploads     map[string]*fakeS3Multipart
	uploadSeq   int
	lastAuthHdr string
	server      *httptest.Server
}

type fakeS3Obj struct {
	data    []byte
	modTime time.Time
}

type fakeS3Multipart struct {
	bucket string
	key    string
	parts  map[int][]byte
}

func newFakeS3Server(t *testing.T, accessKey, secretKey, region string) *fakeS3Server {
	t.Helper()
	f := &fakeS3Server{
		accessKey: accessKey,
		secretKey: secretKey,
		region:    region,
		buckets:   make(map[string]map[string]*fakeS3Obj),
		uploads:   make(map[string]*fakeS3Multipart),
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeS3Server) setSecret(secret string) {
	f.mu.Lock()
	f.secretKey = secret
	f.mu.Unlock()
}

func (f *fakeS3Server) putBucket(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.buckets[name]; !ok {
		f.buckets[name] = make(map[string]*fakeS3Obj)
	}
}

func (f *fakeS3Server) putObject(bucket, key string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.buckets[bucket]; !ok {
		f.buckets[bucket] = make(map[string]*fakeS3Obj)
	}
	cp := append([]byte(nil), data...)
	f.buckets[bucket][key] = &fakeS3Obj{data: cp, modTime: time.Now().UTC().Truncate(time.Second)}
}

func (f *fakeS3Server) getObject(bucket, key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	objs, ok := f.buckets[bucket]
	if !ok {
		return nil, false
	}
	o, ok := objs[key]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), o.data...), true
}

func writeFakeS3Error(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>%s</Code><Message>%s</Message></Error>`, code, msg)
}

// verifySigV4 recomputes the expected AWS SigV4 Authorization header
// against the received request and body.
func (f *fakeS3Server) verifySigV4(r *http.Request, body []byte) (int, string, string) {
	f.mu.Lock()
	ak, sk, reg, allowAnon := f.accessKey, f.secretKey, f.region, f.allowAnon
	f.mu.Unlock()

	auth := r.Header.Get("Authorization")
	f.mu.Lock()
	f.lastAuthHdr = auth
	f.mu.Unlock()

	if auth == "" {
		if allowAnon {
			return 0, "", ""
		}
		return http.StatusForbidden, "AccessDenied", "Anonymous access denied"
	}

	amzDate := r.Header.Get("X-Amz-Date")
	ts, err := time.Parse("20060102T150405Z", amzDate)
	if err != nil {
		return http.StatusForbidden, "AuthorizationHeaderMalformed", "Invalid X-Amz-Date"
	}
	if !strings.Contains(auth, "Credential="+ak+"/") {
		return http.StatusForbidden, "InvalidAccessKeyId", "The AWS Access Key Id you provided does not exist"
	}

	// Re-sign a clone of the incoming request using server-side secretKey.
	probe, _ := http.NewRequest(r.Method, "http://"+r.Host+r.URL.RequestURI(), nil)
	probe.Host = r.Host
	for k, vals := range r.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-type" || lk == "content-md5" {
			for _, v := range vals {
				probe.Header.Add(k, v)
			}
		}
	}
	payloadHash := sha256HexBytes(body)
	if gotHash := r.Header.Get("X-Amz-Content-Sha256"); gotHash != "" && gotHash != payloadHash {
		return http.StatusBadRequest, "XAmzContentSHA256Mismatch", "Payload SHA256 mismatch"
	}
	signS3Request(probe, ak, sk, reg, payloadHash, ts)
	if probe.Header.Get("Authorization") != auth {
		return http.StatusForbidden, "SignatureDoesNotMatch", "The request signature we calculated does not match"
	}
	return 0, "", ""
}

func (f *fakeS3Server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()

	if st, code, msg := f.verifySigV4(r, body); st != 0 {
		writeFakeS3Error(w, st, code, msg)
		return
	}

	// Path-style parsing: "/" -> ListBuckets; "/<bucket>" -> bucket op; "/<bucket>/<key>" -> object op.
	trimmed := strings.TrimPrefix(r.URL.Path, "/")
	if trimmed == "" {
		if r.Method != http.MethodGet {
			writeFakeS3Error(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "Unsupported method")
			return
		}
		f.mu.Lock()
		names := make([]string, 0, len(f.buckets))
		for b := range f.buckets {
			names = append(names, b)
		}
		f.mu.Unlock()
		sort.Strings(names)
		var out strings.Builder
		out.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets>`)
		for _, n := range names {
			fmt.Fprintf(&out, `<Bucket><Name>%s</Name><CreationDate>2026-01-01T00:00:00Z</CreationDate></Bucket>`, n)
		}
		out.WriteString(`</Buckets></ListAllMyBucketsResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, out.String())
		return
	}

	bucket := trimmed
	key := ""
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		bucket = trimmed[:idx]
		key = trimmed[idx+1:]
	}

	q := r.URL.Query()
	if key == "" {
		f.handleBucket(w, r, bucket, q)
		return
	}
	f.handleObject(w, r, bucket, key, q, body)
}

func (f *fakeS3Server) handleBucket(w http.ResponseWriter, r *http.Request, bucket string, q url.Values) {
	f.mu.Lock()
	defer f.mu.Unlock()

	switch r.Method {
	case http.MethodPut:
		if _, ok := f.buckets[bucket]; !ok {
			f.buckets[bucket] = make(map[string]*fakeS3Obj)
		}
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		objs, ok := f.buckets[bucket]
		if !ok {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
			return
		}
		if len(objs) > 0 {
			writeFakeS3Error(w, http.StatusConflict, "BucketNotEmpty", "The bucket you tried to delete is not empty")
			return
		}
		delete(f.buckets, bucket)
		w.WriteHeader(http.StatusNoContent)

	case http.MethodHead:
		if _, ok := f.buckets[bucket]; !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		objs, ok := f.buckets[bucket]
		if !ok {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
			return
		}
		prefix := q.Get("prefix")
		delim := q.Get("delimiter")
		maxKeys := f.maxPageKeys
		if mkStr := q.Get("max-keys"); mkStr != "" {
			if n, err := strconv.Atoi(mkStr); err == nil && n > 0 && (maxKeys == 0 || n < maxKeys) {
				maxKeys = n
			}
		}
		startIdx := 0
		if tok := q.Get("continuation-token"); tok != "" {
			if n, err := strconv.Atoi(tok); err == nil && n >= 0 {
				startIdx = n
			}
		}

		allKeys := make([]string, 0, len(objs))
		for k := range objs {
			if strings.HasPrefix(k, prefix) {
				allKeys = append(allKeys, k)
			}
		}
		sort.Strings(allKeys)

		// Collapse by delimiter into ordered items (files + common prefixes).
		type listItem struct {
			isPrefix bool
			key      string
			obj      *fakeS3Obj
		}
		seenPrefix := make(map[string]bool)
		var items []listItem
		for _, k := range allKeys {
			rel := strings.TrimPrefix(k, prefix)
			if delim != "" {
				if idx := strings.Index(rel, delim); idx >= 0 {
					cp := prefix + rel[:idx+len(delim)]
					if cp == prefix {
						// Folder marker itself
						items = append(items, listItem{key: k, obj: objs[k]})
						continue
					}
					if !seenPrefix[cp] {
						seenPrefix[cp] = true
						items = append(items, listItem{isPrefix: true, key: cp})
					}
					continue
				}
			}
			items = append(items, listItem{key: k, obj: objs[k]})
		}

		endIdx := len(items)
		truncated := false
		nextTok := ""
		if maxKeys > 0 && startIdx+maxKeys < endIdx {
			endIdx = startIdx + maxKeys
			truncated = true
			nextTok = strconv.Itoa(endIdx)
		}
		if startIdx > len(items) {
			startIdx = len(items)
		}

		var out strings.Builder
		out.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult>`)
		fmt.Fprintf(&out, `<IsTruncated>%v</IsTruncated>`, truncated)
		if nextTok != "" {
			fmt.Fprintf(&out, `<NextContinuationToken>%s</NextContinuationToken>`, nextTok)
		}
		for _, it := range items[startIdx:endIdx] {
			if it.isPrefix {
				fmt.Fprintf(&out, `<CommonPrefixes><Prefix>%s</Prefix></CommonPrefixes>`, xmlEscape(it.key))
			} else {
				fmt.Fprintf(&out, `<Contents><Key>%s</Key><LastModified>%s</LastModified><Size>%d</Size></Contents>`,
					xmlEscape(it.key), it.obj.modTime.Format(time.RFC3339), len(it.obj.data))
			}
		}
		out.WriteString(`</ListBucketResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, out.String())
	}
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

func (f *fakeS3Server) handleObject(w http.ResponseWriter, r *http.Request, bucket, key string, q url.Values, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()

	objs, ok := f.buckets[bucket]
	if !ok {
		writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "The specified bucket does not exist")
		return
	}

	// Multipart upload endpoints.
	if r.Method == http.MethodPost && q.Has("uploads") {
		f.uploadSeq++
		uid := fmt.Sprintf("up-%d", f.uploadSeq)
		f.uploads[uid] = &fakeS3Multipart{bucket: bucket, key: key, parts: make(map[int][]byte)}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<InitiateMultipartUploadResult><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, uid)
		return
	}
	if uid := q.Get("uploadId"); uid != "" {
		up, exists := f.uploads[uid]
		if !exists {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchUpload", "Upload not found")
			return
		}
		switch r.Method {
		case http.MethodPut:
			pn, _ := strconv.Atoi(q.Get("partNumber"))
			up.parts[pn] = append([]byte(nil), body...)
			w.Header().Set("ETag", fmt.Sprintf(`"etag-%d"`, pn))
			w.WriteHeader(http.StatusOK)
			return
		case http.MethodPost:
			var req s3CompleteMultipartRequest
			if err := xml.Unmarshal(body, &req); err != nil {
				writeFakeS3Error(w, http.StatusBadRequest, "MalformedXML", err.Error())
				return
			}
			var combined bytes.Buffer
			for _, pt := range req.Parts {
				combined.Write(up.parts[pt.PartNumber])
			}
			objs[key] = &fakeS3Obj{data: combined.Bytes(), modTime: time.Now().UTC().Truncate(time.Second)}
			delete(f.uploads, uid)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CompleteMultipartUploadResult></CompleteMultipartUploadResult>`)
			return
		case http.MethodDelete:
			delete(f.uploads, uid)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}

	switch r.Method {
	case http.MethodHead:
		obj, ok := objs[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		w.WriteHeader(http.StatusOK)

	case http.MethodGet:
		obj, ok := objs[key]
		if !ok {
			writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey", "The specified key does not exist")
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.Header().Set("Last-Modified", obj.modTime.Format(http.TimeFormat))
		_, _ = w.Write(obj.data)

	case http.MethodPut:
		if copySrc := r.Header.Get("X-Amz-Copy-Source"); copySrc != "" {
			decoded, err := url.PathUnescape(strings.TrimPrefix(copySrc, "/"))
			if err != nil {
				writeFakeS3Error(w, http.StatusBadRequest, "InvalidArgument", err.Error())
				return
			}
			idx := strings.IndexByte(decoded, '/')
			if idx <= 0 {
				writeFakeS3Error(w, http.StatusBadRequest, "InvalidArgument", "bad copy source")
				return
			}
			sb, sk := decoded[:idx], decoded[idx+1:]
			srcObjs, sok := f.buckets[sb]
			if !sok {
				writeFakeS3Error(w, http.StatusNotFound, "NoSuchBucket", "source bucket missing")
				return
			}
			so, ok := srcObjs[sk]
			if !ok {
				writeFakeS3Error(w, http.StatusNotFound, "NoSuchKey", "source key missing")
				return
			}
			objs[key] = &fakeS3Obj{data: append([]byte(nil), so.data...), modTime: time.Now().UTC().Truncate(time.Second)}
			w.Header().Set("Content-Type", "application/xml")
			_, _ = io.WriteString(w, `<CopyObjectResult></CopyObjectResult>`)
			return
		}
		objs[key] = &fakeS3Obj{data: append([]byte(nil), body...), modTime: time.Now().UTC().Truncate(time.Second)}
		w.WriteHeader(http.StatusOK)

	case http.MethodDelete:
		delete(objs, key)
		w.WriteHeader(http.StatusNoContent)
	}
}

func TestS3SigV4AndURIEncoding(t *testing.T) {
	if got := s3URIEncode("my folder/file+name 100%.txt", false); got != "my%20folder/file%2Bname%20100%25.txt" {
		t.Fatalf("s3URIEncode(encodeSlash=false) = %q", got)
	}
	if got := s3URIEncode("a/b c", true); got != "a%2Fb%20c" {
		t.Fatalf("s3URIEncode(encodeSlash=true) = %q", got)
	}

	// AWS S3 official SigV4 GetObject reference test vector:
	// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html
	req, err := http.NewRequest(http.MethodGet, "https://examplebucket.s3.amazonaws.com/test.txt", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "examplebucket.s3.amazonaws.com"
	req.Header.Set("Range", "bytes=0-9")
	ts := time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)
	signS3Request(req, "AKIAIOSFODNN7EXAMPLE", "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", "us-east-1", s3EmptySHA256, ts)

	gotAuth := req.Header.Get("Authorization")
	wantSig := "f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"
	if !strings.Contains(gotAuth, "Signature="+wantSig) {
		t.Fatalf("SigV4 Authorization = %q, want Signature=%s", gotAuth, wantSig)
	}
	if req.Header.Get("X-Amz-Date") != "20130524T000000Z" {
		t.Fatalf("X-Amz-Date = %q, want 20130524T000000Z", req.Header.Get("X-Amz-Date"))
	}
}

func TestS3ConfigAndKeyringNeverWritesSecretsToDisk(t *testing.T) {
	cfgDir := t.TempDir()
	store := newMockCredStore()

	entry := s3ProfileEntry{
		Name:        "homelab-minio",
		Endpoint:    "http://10.0.0.5:9000/",
		Region:      "eu-central-1",
		Bucket:      "/backups/",
		AccessKeyID: "AKIA_TEST_KEY",
		PathStyle:   true,
	}
	const secret = "super-secret-s3-key-never-on-disk"
	if err := persistS3Creds(cfgDir, store, entry, secret); err != nil {
		t.Fatalf("persistS3Creds: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(cfgDir, s3ConfigFileName))
	if err != nil {
		t.Fatalf("read s3.json: %v", err)
	}
	if strings.Contains(string(raw), secret) {
		t.Fatalf("s3.json leaked secret key to disk!\n%s", string(raw))
	}
	fi, err := os.Stat(filepath.Join(cfgDir, s3ConfigFileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("s3.json perm = %o, want 0600", fi.Mode().Perm())
	}

	loaded := loadS3Profiles(cfgDir)
	if len(loaded) != 1 || loaded[0].Name != "homelab-minio" || loaded[0].Endpoint != "http://10.0.0.5:9000" || loaded[0].Bucket != "backups" {
		t.Fatalf("loaded profiles = %+v", loaded)
	}
	gotSec, ok := lookupSavedS3Secret(store, loaded[0].Endpoint, loaded[0].AccessKeyID)
	if !ok || gotSec != secret {
		t.Fatalf("lookupSavedS3Secret = (%q, %v), want (%q, true)", gotSec, ok, secret)
	}
}

func TestS3FSAccountBucketOpsPaginationRenameAppendAndMultipart(t *testing.T) {
	srv := newFakeS3Server(t, "AKIA_DEV", "SECRET_DEV", "us-west-2")
	srv.maxPageKeys = 2 // force ListObjectsV2 pagination across multiple pages
	srv.putBucket("alpha")
	srv.putBucket("beta")
	srv.putObject("alpha", "a.txt", []byte("one"))
	srv.putObject("alpha", "b space.txt", []byte("two"))
	srv.putObject("alpha", "c.txt", []byte("three"))
	srv.putObject("alpha", "dir/sub.txt", []byte("nested"))

	// 1) Account-wide mode (bucket == ""): list buckets, create bucket, browse objects with pagination.
	sfs, err := newS3FS("minio", srv.server.URL, "us-west-2", "", "/", "AKIA_DEV", "SECRET_DEV", true, false)
	if err != nil {
		t.Fatalf("newS3FS: %v", err)
	}
	defer sfs.Close()

	roots, err := sfs.ReadDir("/")
	if err != nil {
		t.Fatalf("ReadDir(/): %v", err)
	}
	if len(roots) != 2 || roots[0].Name() != "alpha" || !roots[0].IsDir() || roots[1].Name() != "beta" {
		t.Fatalf("buckets = %+v, want [alpha beta]", roots)
	}

	// Paginated ListObjectsV2 inside /alpha returns 3 files + 1 dir ("dir").
	items, err := sfs.ReadDir("/alpha")
	if err != nil {
		t.Fatalf("ReadDir(/alpha): %v", err)
	}
	names := make(map[string]bool)
	for _, it := range items {
		names[it.Name()] = it.IsDir()
	}
	if len(names) != 4 || !names["dir"] || names["a.txt"] || names["b space.txt"] || names["c.txt"] {
		t.Fatalf("ReadDir(/alpha) = %+v", names)
	}

	// Open file with spaces in key.
	rc, err := sfs.Open("/alpha/b space.txt")
	if err != nil {
		t.Fatalf("Open(space): %v", err)
	}
	got, _ := io.ReadAll(rc)
	_ = rc.Close()
	if string(got) != "two" {
		t.Fatalf("Open(space) = %q, want two", string(got))
	}

	// O_APPEND appends to existing object cleanly.
	wh, err := sfs.OpenFile("/alpha/a.txt", os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("OpenFile(O_APPEND): %v", err)
	}
	if _, err := wh.Write([]byte("+more")); err != nil {
		t.Fatal(err)
	}
	if err := wh.Close(); err != nil {
		t.Fatalf("append Close: %v", err)
	}
	if raw, ok := srv.getObject("alpha", "a.txt"); !ok || string(raw) != "one+more" {
		t.Fatalf("after append alpha/a.txt = (%q, %v), want one+more", string(raw), ok)
	}

	// Server-side Rename of a file and of a directory prefix.
	if err := sfs.Rename("/alpha/c.txt", "/alpha/c_renamed.txt"); err != nil {
		t.Fatalf("Rename file: %v", err)
	}
	if _, ok := srv.getObject("alpha", "c.txt"); ok {
		t.Fatal("old key c.txt still present after Rename")
	}
	if raw, ok := srv.getObject("alpha", "c_renamed.txt"); !ok || string(raw) != "three" {
		t.Fatalf("renamed key = (%q, %v), want three", string(raw), ok)
	}

	if err := sfs.Rename("/alpha/dir", "/alpha/dir2"); err != nil {
		t.Fatalf("Rename dir: %v", err)
	}
	if _, ok := srv.getObject("alpha", "dir/sub.txt"); ok {
		t.Fatal("old prefix dir/sub.txt still present after dir Rename")
	}
	if raw, ok := srv.getObject("alpha", "dir2/sub.txt"); !ok || string(raw) != "nested" {
		t.Fatalf("renamed dir child = (%q, %v), want nested", string(raw), ok)
	}

	// Mkdir & Remove bucket at "/".
	if err := sfs.Mkdir("/gamma", 0o755); err != nil {
		t.Fatalf("Mkdir bucket: %v", err)
	}
	if err := sfs.Remove("/gamma"); err != nil {
		t.Fatalf("Remove empty bucket: %v", err)
	}

	// 2) Virtual-hosted-style URL building check.
	vhFS, err := newS3FS("aws", "https://s3.eu-central-1.amazonaws.com", "eu-central-1", "mybucket", "/", "AK", "SK", false, false)
	if err != nil {
		t.Fatal(err)
	}
	defer vhFS.Close()
	gotURL := vhFS.buildURL("mybucket", "dir/hello world.txt", nil).String()
	if gotURL != "https://mybucket.s3.eu-central-1.amazonaws.com/dir/hello%20world.txt" {
		t.Fatalf("virtual-hosted URL = %q", gotURL)
	}

	// 3) Multipart upload direct verification via s3WriteHandle.uploadMultipart.
	tmp, err := os.CreateTemp("", "lnn-mp-test-*")
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("M"), 128<<10)
	if _, err := tmp.Write(payload); err != nil {
		t.Fatal(err)
	}
	mpHandle := &s3WriteHandle{fs: sfs, bucket: "beta", key: "big.bin", tmp: tmp}
	if err := mpHandle.uploadMultipart(int64(len(payload))); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		t.Fatalf("uploadMultipart: %v", err)
	}
	_ = tmp.Close()
	_ = os.Remove(tmp.Name())
	if raw, ok := srv.getObject("beta", "big.bin"); !ok || !bytes.Equal(raw, payload) {
		t.Fatalf("multipart uploaded bytes mismatch: ok=%v len=%d want=%d", ok, len(raw), len(payload))
	}
}

func TestS3QuickConnectUIEndToEndAndCredsPrompt(t *testing.T) {
	srv := newFakeS3Server(t, "AKIA_UI", "SECRET_UI_1", "us-east-1")
	srv.putBucket("backups")
	srv.putObject("backups", "readme.txt", []byte("hello s3\n"))

	localDir := t.TempDir()
	cfgDir := t.TempDir()
	store := newMockCredStore()
	if err := os.WriteFile(filepath.Join(localDir, "local.txt"), []byte("uploaded"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewModelWithDirs(localDir, localDir).(*model)
	m.Update(tea.WindowSizeMsg{Width: 80, Height: 24})
	m.s3ConfigDir = cfgDir
	m.s3Creds = store

	// 1) F9 -> Connections -> hotkey '3' (S3 submenu) -> hotkey 'q' (Quick Connect (S3)).
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Panel
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Ops
	drive(m, tea.KeyMsg{Type: tea.KeyRight}) // Connections
	drive(m, keyRune('3'))                   // S3 submenu
	if m.menu == nil || !m.menu.subOpen {
		t.Fatal("S3 cascading submenu did not open")
	}
	drive(m, keyRune('q')) // Quick Connect (S3)...
	if m.pop == nil || m.pop.kind != popS3QuickConnect || m.pop.s3qc == nil {
		t.Fatalf("Quick Connect (S3) dialog did not open: pop=%+v", m.pop)
	}

	// Verify exact 80x24 geometry of Quick Connect (S3) dialog.
	qcLines := strings.Split(m.View(), "\n")
	if len(qcLines) != 24 {
		t.Fatalf("Quick Connect (S3) height = %d, want 24", len(qcLines))
	}
	for i, ln := range qcLines {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("Quick Connect (S3) row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}

	// Fill form: Shift+Tab to Name -> "myminio", Tab to Endpoint (Ctrl+U + srv.server.URL),
	// Tab to Region (keep us-east-1), Tab to Bucket (leave blank -> all buckets),
	// Tab to Access Key -> "AKIA_UI", Tab to Secret Key -> "SECRET_UI_1",
	// Tab to PathStyle (already true), Tab to SkipVerify (false), Tab to Save -> Space, Enter!
	drive(m, tea.KeyMsg{Type: tea.KeyShiftTab}) // Name
	for _, r := range "myminio" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyTab))   // Endpoint
	drive(m, keyType(tea.KeyCtrlU)) // clear default endpoint
	for _, r := range srv.server.URL {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyTab)) // Region
	drive(m, keyType(tea.KeyTab)) // Bucket
	drive(m, keyType(tea.KeyTab)) // Access Key
	for _, r := range "AKIA_UI" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyTab)) // Secret Key
	for _, r := range "SECRET_UI_1" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyTab)) // Path-style (true)
	drive(m, keyType(tea.KeyTab)) // Skip TLS
	drive(m, keyType(tea.KeyTab)) // Save profile
	drive(m, keyRune(' '))        // check Save
	drive(m, keyType(tea.KeyEnter))

	p0 := m.panels[0]
	if p0.s3 == nil || p0.s3.displayPrefix() != "s3://myminio" {
		t.Fatalf("panel 0 not connected to s3://myminio: s3=%+v msg=%q", p0.s3, m.message)
	}
	if !strings.Contains(stripSGR(m.View()), "backups") {
		t.Fatalf("S3 root listing missing bucket backups:\n%s", stripSGR(m.View()))
	}

	// 2) Enter "backups" bucket -> F3 view, F4 edit+save, F5 copy S3<->local, F7 mkdir, F8 delete.
	selectEntry(t, m, "backups")
	drive(m, keyType(tea.KeyEnter))
	if p0.path != "/backups" {
		t.Fatalf("after Enter bucket path = %q, want /backups", p0.path)
	}

	selectEntry(t, m, "readme.txt")
	drive(m, keyType(tea.KeyF3))
	if m.viewer == nil || m.viewer.rw || !strings.Contains(strings.Join(m.viewer.lines, "\n"), "hello s3") {
		t.Fatalf("F3 on S3 object failed: viewer=%+v", m.viewer)
	}
	drive(m, keyType(tea.KeyEsc))

	drive(m, keyType(tea.KeyF4))
	drive(m, keyRune('*'))
	drive(m, keyType(tea.KeyCtrlS))
	drive(m, keyType(tea.KeyEsc))
	if got, ok := srv.getObject("backups", "readme.txt"); !ok || !strings.HasPrefix(string(got), "*hello s3") {
		t.Fatalf("F4 save to S3 failed: got=%q ok=%v", string(got), ok)
	}

	// F5 Copy S3 -> local.
	selectEntry(t, m, "readme.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, err := os.ReadFile(filepath.Join(localDir, "readme.txt")); err != nil || !strings.HasPrefix(string(got), "*hello s3") {
		t.Fatalf("S3->local F5 copy failed: got=%q err=%v msg=%q", string(got), err, m.message)
	}

	// F5 Copy local -> S3.
	drive(m, keyType(tea.KeyTab))
	selectEntry(t, m, "local.txt")
	drive(m, keyType(tea.KeyF5))
	drive(m, keyType(tea.KeyEnter))
	if got, ok := srv.getObject("backups", "local.txt"); !ok || string(got) != "uploaded" {
		t.Fatalf("local->S3 F5 copy failed: got=%q ok=%v msg=%q", string(got), ok, m.message)
	}

	// F7 Mkdir & F8 Delete inside bucket.
	drive(m, keyType(tea.KeyTab))
	drive(m, keyType(tea.KeyF7))
	for _, r := range "newdir" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyEnter))
	if _, ok := srv.getObject("backups", "newdir/"); !ok {
		t.Fatalf("S3 F7 mkdir marker missing; msg=%q", m.message)
	}

	selectEntry(t, m, "local.txt")
	drive(m, keyType(tea.KeyF8))
	drive(m, keyRune('y'))
	if _, ok := srv.getObject("backups", "local.txt"); ok {
		t.Fatalf("S3 F8 delete failed; msg=%q", m.message)
	}

	// 3) Disconnect returns cleanly to localDir.
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('d'))
	if p0.isRemote() || p0.path != localDir {
		t.Fatalf("Disconnect failed: isRemote=%v path=%q want=%q", p0.isRemote(), p0.path, localDir)
	}

	// 4) Rotate server secret -> reconnect via saved bookmark in Connections -> S3 -> myminio:
	//    stale keyring secret gets rejected and raises S3 Credentials dialog!
	srv.setSecret("SECRET_UI_2")
	drive(m, keyType(tea.KeyF9))
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, tea.KeyMsg{Type: tea.KeyRight})
	drive(m, keyRune('3'))                  // S3 submenu
	drive(m, tea.KeyMsg{Type: tea.KeyDown}) // myminio (skips sep)
	drive(m, keyType(tea.KeyEnter))

	if m.pop == nil || m.pop.kind != popS3Creds || m.pop.s3c == nil {
		t.Fatalf("expected S3 Credentials dialog after rotated secret, got pop=%+v msg=%q", m.pop, m.message)
	}
	// Verify S3 Credentials dialog renders exact 80x24 width.
	for i, ln := range strings.Split(m.View(), "\n") {
		if vw := visWidth(ln); vw != 80 {
			t.Errorf("S3 Credentials row %d width = %d, want 80:\n%q", i, vw, stripSGR(ln))
		}
	}
	// Focus starts on Secret Key since Access Key is prefilled. Enter new secret, check Save, Connect.
	for _, r := range "SECRET_UI_2" {
		drive(m, keyRune(r))
	}
	drive(m, keyType(tea.KeyTab)) // Save secret checkbox
	drive(m, keyRune(' '))
	drive(m, keyType(tea.KeyEnter))

	if p0.s3 == nil || p0.s3.displayPrefix() != "s3://myminio" {
		t.Fatalf("re-auth connect failed: s3=%+v msg=%q", p0.s3, m.message)
	}
	// Confirm new secret was persisted in keyring store.
	if gotSec, ok := lookupSavedS3Secret(store, srv.server.URL, "AKIA_UI"); !ok || gotSec != "SECRET_UI_2" {
		t.Fatalf("updated secret in keyring = (%q, %v), want SECRET_UI_2", gotSec, ok)
	}
}
