package ui

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var s3ConnSeq atomic.Uint64

const (
	s3EmptySHA256          = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	s3MultipartThreshold   = 16 << 20 // 16 MiB: switch to S3 Multipart Upload above this size
	s3MultipartPartSize    = 8 << 20  // 8 MiB per part
	s3DefaultDialTimeout   = 15 * time.Second
	s3DefaultHeaderTimeout = 30 * time.Second
)

// s3APIError represents a structured S3 REST XML error response.
type s3APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *s3APIError) Error() string {
	if e.Code != "" && e.Message != "" {
		return fmt.Sprintf("S3 %s (%d): %s", e.Code, e.StatusCode, e.Message)
	}
	if e.Code != "" {
		return fmt.Sprintf("S3 %s (%d)", e.Code, e.StatusCode)
	}
	if e.Message != "" {
		return fmt.Sprintf("S3 HTTP %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("S3 HTTP %d", e.StatusCode)
}

func isS3AuthError(err error) bool {
	var apiErr *s3APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.Code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "AccessDenied",
		"ExpiredToken", "InvalidToken", "InvalidSecurity", "AccountProblem",
		"AuthorizationHeaderMalformed":
		return true
	}
	return apiErr.StatusCode == http.StatusUnauthorized || apiErr.StatusCode == http.StatusForbidden
}

func isS3NotFoundError(err error) bool {
	var apiErr *s3APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == http.StatusNotFound || apiErr.Code == "NoSuchKey" || apiErr.Code == "NoSuchBucket"
}

// s3URIEncode implements strict RFC 3986 percent-encoding required by
// AWS Signature Version 4. Unlike url.QueryEscape, spaces encode as %20
// (never '+') and unreserved characters (- _ . ~) stay unescaped.
func s3URIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else if c == '/' && !encodeSlash {
			b.WriteByte('/')
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func hmacSHA256(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func sha256HexBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sha256HexFile(f *os.File) (string, int64, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// signS3Request signs an HTTP request using AWS Signature Version 4.
// When accessKeyID is empty, the request is left unsigned (anonymous
// public bucket access).
func signS3Request(req *http.Request, accessKeyID, secretKey, region, payloadHash string, now time.Time) {
	if payloadHash == "" {
		payloadHash = s3EmptySHA256
	}
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if strings.TrimSpace(accessKeyID) == "" {
		return
	}
	utc := now.UTC()
	amzDate := utc.Format("20060102T150405Z")
	dateStamp := utc.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	// Strip standard default ports so Host matches net/http's wire header.
	if req.URL.Scheme == "https" && strings.HasSuffix(host, ":443") {
		host = strings.TrimSuffix(host, ":443")
	} else if req.URL.Scheme == "http" && strings.HasSuffix(host, ":80") {
		host = strings.TrimSuffix(host, ":80")
	}

	canonicalURI := req.URL.RawPath
	if canonicalURI == "" {
		canonicalURI = s3URIEncode(req.URL.Path, false)
	}
	if canonicalURI == "" {
		canonicalURI = "/"
	}

	// Canonical query string: RFC 3986 encoded, sorted by key then value.
	q := req.URL.Query()
	type qPair struct{ k, v string }
	var pairs []qPair
	for k, vals := range q {
		ek := s3URIEncode(k, true)
		if len(vals) == 0 {
			pairs = append(pairs, qPair{k: ek, v: ""})
			continue
		}
		for _, v := range vals {
			pairs = append(pairs, qPair{k: ek, v: s3URIEncode(v, true)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	var cq strings.Builder
	for i, p := range pairs {
		if i > 0 {
			cq.WriteByte('&')
		}
		cq.WriteString(p.k)
		cq.WriteByte('=')
		cq.WriteString(p.v)
	}

	// Canonical headers: host + all x-amz-* + content-type / content-md5 when set.
	hdrMap := map[string]string{
		"host": strings.TrimSpace(host),
	}
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-type" || lk == "content-md5" || lk == "range" {
			cleaned := make([]string, len(vals))
			for i, v := range vals {
				cleaned[i] = collapseSpaces(strings.TrimSpace(v))
			}
			hdrMap[lk] = strings.Join(cleaned, ",")
		}
	}
	keys := make([]string, 0, len(hdrMap))
	for k := range hdrMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHdrs strings.Builder
	for _, k := range keys {
		canonHdrs.WriteString(k)
		canonHdrs.WriteByte(':')
		canonHdrs.WriteString(hdrMap[k])
		canonHdrs.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonReq := strings.Join([]string{
		req.Method,
		canonicalURI,
		cq.String(),
		canonHdrs.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, normalizeS3Region(region))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		sha256HexBytes([]byte(canonReq)),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA256(kDate, normalizeS3Region(region))
	kService := hmacSHA256(kRegion, "s3")
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	auth := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKeyID, scope, signedHeaders, signature)
	req.Header.Set("Authorization", auth)
}

func collapseSpaces(s string) string {
	var b strings.Builder
	inSpace := false
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			if !inSpace {
				b.WriteByte(' ')
				inSpace = true
			}
			continue
		}
		inSpace = false
		b.WriteByte(s[i])
	}
	return b.String()
}

// s3FileInfo implements os.FileInfo for S3 buckets, virtual folders, and objects.
type s3FileInfo struct {
	name    string
	size    int64
	mode    os.FileMode
	modTime time.Time
}

func (fi s3FileInfo) Name() string       { return fi.name }
func (fi s3FileInfo) Size() int64        { return fi.size }
func (fi s3FileInfo) Mode() os.FileMode  { return fi.mode }
func (fi s3FileInfo) ModTime() time.Time { return fi.modTime }
func (fi s3FileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi s3FileInfo) Sys() any           { return nil }

// XML response types for S3 REST API.
type s3ErrorXML struct {
	Code    string `xml:"Code"`
	Message string `xml:"Message"`
}

type s3ListBucketsResult struct {
	Buckets []struct {
		Name         string `xml:"Name"`
		CreationDate string `xml:"CreationDate"`
	} `xml:"Buckets>Bucket"`
}

type s3ListObjectsV2Result struct {
	IsTruncated           bool   `xml:"IsTruncated"`
	NextContinuationToken string `xml:"NextContinuationToken"`
	Contents              []struct {
		Key          string `xml:"Key"`
		LastModified string `xml:"LastModified"`
		Size         int64  `xml:"Size"`
	} `xml:"Contents"`
	CommonPrefixes []struct {
		Prefix string `xml:"Prefix"`
	} `xml:"CommonPrefixes"`
}

type s3InitiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

type s3CompleteMultipartRequest struct {
	XMLName xml.Name          `xml:"CompleteMultipartUpload"`
	Parts   []s3CompletedPart `xml:"Part"`
}

type s3CompletedPart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

// s3FS implements fileSystem over S3 REST API (AWS S3, MinIO, Cloudflare R2,
// Backblaze B2, Ceph, DigitalOcean Spaces, etc.) with pure-Go SigV4 signing.
//
// When bucket != "", "/" maps to the root of that bucket.
// When bucket == "", "/" lists all buckets via ListBuckets and "/<bucket>/..."
// browses objects inside each bucket.
type s3FS struct {
	id          string
	alias       string
	endpoint    string
	endpointURL *url.URL
	region      string
	bucket      string // optional pinned bucket; empty = account-wide bucket listing at "/"
	homeDir     string
	accessKeyID string
	secretKey   string
	pathStyle   bool
	client      *http.Client
	now         func() time.Time
	saveWarn    string

	cacheMu  sync.Mutex
	dirCache map[string][]s3FileInfo

	closeOnce sync.Once
}

func newS3FS(alias, endpoint, region, bucket, homeDir, accessKeyID, secretKey string, pathStyle, skipTLSVerify bool) (*s3FS, error) {
	ep, err := normalizeS3Endpoint(endpoint)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(ep)
	if err != nil {
		return nil, err
	}
	reg := normalizeS3Region(region)
	bkt := strings.Trim(strings.TrimSpace(bucket), "/")
	home := path.Clean("/" + strings.TrimSpace(homeDir))
	if home == "." || home == "" {
		home = "/"
	}
	if alias == "" {
		alias = defaultS3Alias(ep, bkt)
	}

	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   s3DefaultDialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ResponseHeaderTimeout: s3DefaultHeaderTimeout,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   8,
		TLSClientConfig: &tls.Config{
			MinVersion:         tls.VersionTLS12,
			InsecureSkipVerify: skipTLSVerify,
		},
	}

	return &s3FS{
		id:          fmt.Sprintf("s3:%d", s3ConnSeq.Add(1)),
		alias:       alias,
		endpoint:    ep,
		endpointURL: u,
		region:      reg,
		bucket:      bkt,
		homeDir:     home,
		accessKeyID: strings.TrimSpace(accessKeyID),
		secretKey:   secretKey,
		pathStyle:   pathStyle,
		client:      &http.Client{Transport: tr},
		now:         time.Now,
		dirCache:    make(map[string][]s3FileInfo),
	}, nil
}

// displayPrefix returns "s3://<alias>" (or "s3://<alias>/<bucket>" if alias
// doesn't already identify the pinned bucket).
func (s *s3FS) displayPrefix() string {
	return "s3://" + s.alias
}

func (s *s3FS) Close() error {
	s.closeOnce.Do(func() {
		if s.client != nil {
			s.client.CloseIdleConnections()
		}
	})
	return nil
}

func (s *s3FS) clearCache() {
	s.cacheMu.Lock()
	s.dirCache = make(map[string][]s3FileInfo)
	s.cacheMu.Unlock()
}

func (s *s3FS) cacheDir(dir string, entries []s3FileInfo) {
	cp := make([]s3FileInfo, len(entries))
	copy(cp, entries)
	s.cacheMu.Lock()
	s.dirCache[path.Clean(dir)] = cp
	s.cacheMu.Unlock()
}

func (s *s3FS) lookupCached(p string) (s3FileInfo, bool) {
	clean := path.Clean(p)
	parent := path.Dir(clean)
	base := path.Base(clean)
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	entries, ok := s.dirCache[parent]
	if !ok {
		return s3FileInfo{}, false
	}
	for _, e := range entries {
		if e.name == base {
			return e, true
		}
	}
	return s3FileInfo{}, false
}

// splitPath maps a VFS POSIX path into (bucket, key).
//   - Pinned bucket mode (s.bucket != ""): "/" -> (s.bucket, ""), "/a/b" -> (s.bucket, "a/b").
//   - Account mode (s.bucket == ""): "/" -> ("", ""), "/mybkt" -> ("mybkt", ""), "/mybkt/a/b" -> ("mybkt", "a/b").
func (s *s3FS) splitPath(p string) (bucket, key string) {
	clean := path.Clean("/" + strings.TrimSpace(p))
	trimmed := strings.TrimPrefix(clean, "/")
	if s.bucket != "" {
		return s.bucket, trimmed
	}
	if trimmed == "" {
		return "", ""
	}
	if idx := strings.IndexByte(trimmed, '/'); idx >= 0 {
		return trimmed[:idx], trimmed[idx+1:]
	}
	return trimmed, ""
}

// buildURL constructs the request URL for (bucket, key, query),
// setting both Path and RawPath so SigV4 and net/http agree byte-for-byte.
func (s *s3FS) buildURL(bucket, key string, query url.Values) *url.URL {
	u := *s.endpointURL
	basePath := strings.TrimRight(u.Path, "/")
	baseRaw := s3URIEncode(basePath, false)

	var decodedPath, rawPath string
	if bucket == "" {
		decodedPath = basePath + "/"
		rawPath = baseRaw + "/"
	} else if s.pathStyle {
		decodedPath = basePath + "/" + bucket
		rawPath = baseRaw + "/" + s3URIEncode(bucket, true)
		if key != "" {
			decodedPath += "/" + key
			rawPath += "/" + s3URIEncode(key, false)
		}
	} else {
		u.Host = bucket + "." + u.Host
		decodedPath = basePath + "/" + key
		rawPath = baseRaw + "/" + s3URIEncode(key, false)
	}

	u.Path = decodedPath
	u.RawPath = rawPath
	if len(query) > 0 {
		u.RawQuery = query.Encode()
	} else {
		u.RawQuery = ""
	}
	return &u
}

func (s *s3FS) doRequest(ctx context.Context, method, bucket, key string, query url.Values, body io.Reader, contentLen int64, payloadHash string, extraHeaders map[string]string) (*http.Response, error) {
	u := s.buildURL(bucket, key, query)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), body)
	if err != nil {
		return nil, err
	}
	// Preserve exact RawPath produced by buildURL.
	req.URL.RawPath = u.RawPath
	if contentLen >= 0 {
		req.ContentLength = contentLen
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	nowFn := s.now
	if nowFn == nil {
		nowFn = time.Now
	}
	signS3Request(req, s.accessKeyID, s.secretKey, s.region, payloadHash, nowFn())
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return resp, nil
	}
	apiErr := parseS3ErrorResponse(resp)
	_ = resp.Body.Close()
	return nil, apiErr
}

func parseS3ErrorResponse(resp *http.Response) *s3APIError {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	var parsed s3ErrorXML
	if len(body) > 0 && xml.Unmarshal(body, &parsed) == nil && (parsed.Code != "" || parsed.Message != "") {
		return &s3APIError{
			StatusCode: resp.StatusCode,
			Code:       strings.TrimSpace(parsed.Code),
			Message:    strings.TrimSpace(parsed.Message),
		}
	}
	return &s3APIError{
		StatusCode: resp.StatusCode,
		Message:    strings.TrimSpace(http.StatusText(resp.StatusCode)),
	}
}

func parseS3Time(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, http.TimeFormat} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// fileSystem path helpers.
func (s *s3FS) ID() string                 { return s.id }
func (s *s3FS) Join(elem ...string) string { return path.Join(elem...) }
func (s *s3FS) Dir(p string) string        { return path.Dir(p) }
func (s *s3FS) Base(p string) string       { return path.Base(p) }
func (s *s3FS) Clean(p string) string      { return path.Clean(p) }
func (s *s3FS) IsAbs(p string) bool        { return path.IsAbs(p) }

func (s *s3FS) IsSubpath(src, dst string) bool {
	a := path.Clean(src)
	b := path.Clean(dst)
	if a == b {
		return true
	}
	if !strings.HasSuffix(a, "/") {
		a += "/"
	}
	return strings.HasPrefix(b, a)
}

func (s *s3FS) SameFile(p1, p2 string, _, _ os.FileInfo) bool {
	return path.Clean(p1) == path.Clean(p2)
}

// ReadDir lists either all buckets (at "/" in account mode) or the
// objects & virtual subdirectories under prefix via ListObjectsV2.
func (s *s3FS) ReadDir(p string) ([]os.FileInfo, error) {
	return s.readDirCtx(context.Background(), p)
}

func (s *s3FS) readDirCtx(ctx context.Context, p string) ([]os.FileInfo, error) {
	clean := path.Clean("/" + strings.TrimSpace(p))
	bucket, key := s.splitPath(clean)

	if bucket == "" {
		resp, err := s.doRequest(ctx, http.MethodGet, "", "", nil, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		var res s3ListBucketsResult
		if err := xml.NewDecoder(resp.Body).Decode(&res); err != nil {
			return nil, fmt.Errorf("parse ListBuckets XML: %w", err)
		}
		entries := make([]s3FileInfo, 0, len(res.Buckets))
		out := make([]os.FileInfo, 0, len(res.Buckets))
		for _, b := range res.Buckets {
			if b.Name == "" {
				continue
			}
			fi := s3FileInfo{
				name:    b.Name,
				mode:    os.ModeDir | 0o755,
				modTime: parseS3Time(b.CreationDate),
			}
			entries = append(entries, fi)
			out = append(out, fi)
		}
		s.cacheDir(clean, entries)
		return out, nil
	}

	prefix := ""
	if key != "" {
		prefix = strings.TrimSuffix(key, "/") + "/"
	}

	var (
		entries   []s3FileInfo
		seenDirs  = make(map[string]bool)
		seenFiles = make(map[string]bool)
		token     string
	)
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("delimiter", "/")
		if prefix != "" {
			q.Set("prefix", prefix)
		}
		if token != "" {
			q.Set("continuation-token", token)
		}

		resp, err := s.doRequest(ctx, http.MethodGet, bucket, "", q, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			return nil, err
		}
		var page s3ListObjectsV2Result
		decErr := xml.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if decErr != nil {
			return nil, fmt.Errorf("parse ListObjectsV2 XML: %w", decErr)
		}

		for _, cp := range page.CommonPrefixes {
			rel := strings.TrimPrefix(cp.Prefix, prefix)
			name := strings.TrimSuffix(rel, "/")
			if name == "" || strings.Contains(name, "/") || seenDirs[name] {
				continue
			}
			seenDirs[name] = true
			entries = append(entries, s3FileInfo{
				name: name,
				mode: os.ModeDir | 0o755,
			})
		}

		for _, obj := range page.Contents {
			if obj.Key == prefix {
				// Skip folder marker object for the current directory itself.
				continue
			}
			rel := strings.TrimPrefix(obj.Key, prefix)
			if rel == "" || strings.HasSuffix(rel, "/") || strings.Contains(rel, "/") {
				continue
			}
			if seenDirs[rel] || seenFiles[rel] {
				continue
			}
			seenFiles[rel] = true
			entries = append(entries, s3FileInfo{
				name:    rel,
				size:    obj.Size,
				mode:    0o644,
				modTime: parseS3Time(obj.LastModified),
			})
		}

		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}

	s.cacheDir(clean, entries)
	out := make([]os.FileInfo, len(entries))
	for i := range entries {
		out[i] = entries[i]
	}
	return out, nil
}

func (s *s3FS) Stat(p string) (os.FileInfo, error) {
	return s.Lstat(p)
}

func (s *s3FS) Lstat(p string) (os.FileInfo, error) {
	clean := path.Clean("/" + strings.TrimSpace(p))
	if clean == "/" {
		return s3FileInfo{name: "/", mode: os.ModeDir | 0o755}, nil
	}
	if cached, ok := s.lookupCached(clean); ok {
		return cached, nil
	}

	bucket, key := s.splitPath(clean)
	if bucket == "" {
		return s3FileInfo{name: "/", mode: os.ModeDir | 0o755}, nil
	}

	// Bucket root directory in account-wide mode.
	if key == "" {
		resp, err := s.doRequest(context.Background(), http.MethodHead, bucket, "", nil, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			if isS3NotFoundError(err) {
				return nil, os.ErrNotExist
			}
			return nil, err
		}
		_ = resp.Body.Close()
		return s3FileInfo{name: bucket, mode: os.ModeDir | 0o755}, nil
	}

	// 1) Try HEAD on the exact object key.
	resp, err := s.doRequest(context.Background(), http.MethodHead, bucket, key, nil, nil, 0, s3EmptySHA256, nil)
	if err == nil {
		size := resp.ContentLength
		if size < 0 {
			if cl, perr := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64); perr == nil {
				size = cl
			}
		}
		modTime := parseS3Time(resp.Header.Get("Last-Modified"))
		_ = resp.Body.Close()
		return s3FileInfo{
			name:    path.Base(clean),
			size:    size,
			mode:    0o644,
			modTime: modTime,
		}, nil
	}
	if !isS3NotFoundError(err) {
		return nil, err
	}

	// 2) Check whether "<key>/" exists as a virtual directory or folder marker.
	q := url.Values{}
	q.Set("list-type", "2")
	q.Set("prefix", strings.TrimSuffix(key, "/")+"/")
	q.Set("max-keys", "1")
	lresp, lerr := s.doRequest(context.Background(), http.MethodGet, bucket, "", q, nil, 0, s3EmptySHA256, nil)
	if lerr != nil {
		if isS3NotFoundError(lerr) {
			return nil, os.ErrNotExist
		}
		return nil, lerr
	}
	var res s3ListObjectsV2Result
	decErr := xml.NewDecoder(lresp.Body).Decode(&res)
	_ = lresp.Body.Close()
	if decErr != nil {
		return nil, decErr
	}
	if len(res.Contents) > 0 || len(res.CommonPrefixes) > 0 {
		return s3FileInfo{name: path.Base(clean), mode: os.ModeDir | 0o755}, nil
	}
	return nil, os.ErrNotExist
}

func (s *s3FS) Open(p string) (io.ReadCloser, error) {
	bucket, key := s.splitPath(p)
	if bucket == "" || key == "" {
		return nil, errors.New("cannot open S3 bucket or root as a file")
	}
	resp, err := s.doRequest(context.Background(), http.MethodGet, bucket, key, nil, nil, 0, s3EmptySHA256, nil)
	if err != nil {
		if isS3NotFoundError(err) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	return resp.Body, nil
}

// s3WriteHandle buffers writes into a local temp file and uploads the
// object on Close (single PutObject <= 16 MiB, Multipart Upload above
// 16 MiB) so exact Content-Length and SHA-256 are guaranteed across all
// S3-compatible servers.
type s3WriteHandle struct {
	fs     *s3FS
	bucket string
	key    string
	tmp    *os.File
	closed bool
}

func (h *s3WriteHandle) Write(p []byte) (int, error) {
	return h.tmp.Write(p)
}

func (h *s3WriteHandle) Sync() error {
	return h.tmp.Sync()
}

func (h *s3WriteHandle) Truncate(size int64) error {
	return h.tmp.Truncate(size)
}

func (h *s3WriteHandle) Close() error {
	if h.closed {
		return nil
	}
	h.closed = true
	tmpPath := h.tmp.Name()
	defer func() {
		_ = h.tmp.Close()
		_ = os.Remove(tmpPath)
	}()

	fi, err := h.tmp.Stat()
	if err != nil {
		return err
	}
	size := fi.Size()

	var uploadErr error
	if size <= s3MultipartThreshold {
		uploadErr = h.uploadSingle(size)
	} else {
		uploadErr = h.uploadMultipart(size)
	}
	if uploadErr != nil {
		return uploadErr
	}
	h.fs.clearCache()
	return nil
}

func (h *s3WriteHandle) uploadSingle(size int64) error {
	hashHex, n, err := sha256HexFile(h.tmp)
	if err != nil {
		return err
	}
	if n == 0 {
		resp, err := h.fs.doRequest(context.Background(), http.MethodPut, h.bucket, h.key, nil, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	resp, err := h.fs.doRequest(context.Background(), http.MethodPut, h.bucket, h.key, nil, h.tmp, n, hashHex, nil)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (h *s3WriteHandle) uploadMultipart(totalSize int64) error {
	ctx := context.Background()
	initQ := url.Values{}
	initQ.Set("uploads", "")
	initResp, err := h.fs.doRequest(ctx, http.MethodPost, h.bucket, h.key, initQ, nil, 0, s3EmptySHA256, nil)
	if err != nil {
		return err
	}
	var initRes s3InitiateMultipartResult
	decErr := xml.NewDecoder(initResp.Body).Decode(&initRes)
	_ = initResp.Body.Close()
	if decErr != nil {
		return fmt.Errorf("parse CreateMultipartUpload XML: %w", decErr)
	}
	if initRes.UploadID == "" {
		return errors.New("S3 CreateMultipartUpload returned empty UploadId")
	}

	abort := func() {
		aq := url.Values{}
		aq.Set("uploadId", initRes.UploadID)
		if resp, aerr := h.fs.doRequest(ctx, http.MethodDelete, h.bucket, h.key, aq, nil, 0, s3EmptySHA256, nil); aerr == nil {
			_ = resp.Body.Close()
		}
	}

	if _, err := h.tmp.Seek(0, io.SeekStart); err != nil {
		abort()
		return err
	}

	buf := make([]byte, s3MultipartPartSize)
	var parts []s3CompletedPart
	var offset int64
	partNum := 1
	for offset < totalSize {
		want := int64(len(buf))
		if rem := totalSize - offset; rem < want {
			want = rem
		}
		chunk := buf[:want]
		if _, err := io.ReadFull(h.tmp, chunk); err != nil {
			abort()
			return err
		}
		pq := url.Values{}
		pq.Set("partNumber", strconv.Itoa(partNum))
		pq.Set("uploadId", initRes.UploadID)
		partResp, err := h.fs.doRequest(ctx, http.MethodPut, h.bucket, h.key, pq, bytes.NewReader(chunk), int64(len(chunk)), sha256HexBytes(chunk), nil)
		if err != nil {
			abort()
			return err
		}
		etag := partResp.Header.Get("ETag")
		_ = partResp.Body.Close()
		parts = append(parts, s3CompletedPart{PartNumber: partNum, ETag: etag})
		offset += want
		partNum++
	}

	payload, err := xml.Marshal(s3CompleteMultipartRequest{Parts: parts})
	if err != nil {
		abort()
		return err
	}
	cq := url.Values{}
	cq.Set("uploadId", initRes.UploadID)
	compResp, err := h.fs.doRequest(ctx, http.MethodPost, h.bucket, h.key, cq, bytes.NewReader(payload), int64(len(payload)), sha256HexBytes(payload), map[string]string{
		"Content-Type": "application/xml",
	})
	if err != nil {
		abort()
		return err
	}
	return compResp.Body.Close()
}

func (s *s3FS) OpenFile(p string, flag int, _ os.FileMode) (writeFileHandle, error) {
	bucket, key := s.splitPath(p)
	if bucket == "" || key == "" {
		return nil, errors.New("cannot create file at S3 bucket root; enter a bucket first")
	}
	tmp, err := os.CreateTemp("", "lnn-s3-upload-*")
	if err != nil {
		return nil, err
	}
	if flag&os.O_APPEND != 0 {
		// Download existing content first so append preserves prior bytes.
		rc, oerr := s.Open(p)
		if oerr == nil {
			_, cerr := io.Copy(tmp, rc)
			_ = rc.Close()
			if cerr != nil {
				name := tmp.Name()
				_ = tmp.Close()
				_ = os.Remove(name)
				return nil, cerr
			}
		} else if !errors.Is(oerr, os.ErrNotExist) {
			name := tmp.Name()
			_ = tmp.Close()
			_ = os.Remove(name)
			return nil, oerr
		}
	}
	return &s3WriteHandle{
		fs:     s,
		bucket: bucket,
		key:    key,
		tmp:    tmp,
	}, nil
}

// Mkdir creates either a new S3 bucket (when at "/" in account-wide
// mode) or a zero-byte folder marker object ("<key>/").
func (s *s3FS) Mkdir(p string, _ os.FileMode) error {
	bucket, key := s.splitPath(p)
	if bucket == "" {
		return errors.New("invalid S3 directory path")
	}
	if key == "" {
		// CreateBucket
		var body io.Reader
		var contentLen int64
		hashHex := s3EmptySHA256
		var hdrs map[string]string
		if s.region != "" && s.region != "us-east-1" {
			xmlBody := fmt.Sprintf(`<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>%s</LocationConstraint></CreateBucketConfiguration>`, s.region)
			b := []byte(xmlBody)
			body = bytes.NewReader(b)
			contentLen = int64(len(b))
			hashHex = sha256HexBytes(b)
			hdrs = map[string]string{"Content-Type": "application/xml"}
		}
		resp, err := s.doRequest(context.Background(), http.MethodPut, bucket, "", nil, body, contentLen, hashHex, hdrs)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		s.clearCache()
		return nil
	}

	markerKey := strings.TrimSuffix(key, "/") + "/"
	resp, err := s.doRequest(context.Background(), http.MethodPut, bucket, markerKey, nil, nil, 0, s3EmptySHA256, nil)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	s.clearCache()
	return nil
}

func (s *s3FS) MkdirAll(p string, perm os.FileMode) error {
	clean := path.Clean("/" + strings.TrimSpace(p))
	if clean == "/" {
		return nil
	}
	// In S3, creating the leaf folder marker makes all virtual parent
	// prefixes visible immediately without creating intermediate buckets.
	return s.Mkdir(clean, perm)
}

func (s *s3FS) Remove(p string) error {
	bucket, key := s.splitPath(p)
	if bucket == "" {
		return errors.New("cannot remove S3 root")
	}
	if key == "" {
		// DeleteBucket (must already be empty; removeTree empties it first).
		resp, err := s.doRequest(context.Background(), http.MethodDelete, bucket, "", nil, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		s.clearCache()
		return nil
	}

	// Check whether p is a directory so we remove its folder marker ("key/").
	isDir := false
	if cached, ok := s.lookupCached(p); ok {
		isDir = cached.IsDir()
	} else if fi, err := s.Lstat(p); err == nil {
		isDir = fi.IsDir()
	}

	targetKey := key
	if isDir {
		targetKey = strings.TrimSuffix(key, "/") + "/"
	}
	resp, err := s.doRequest(context.Background(), http.MethodDelete, bucket, targetKey, nil, nil, 0, s3EmptySHA256, nil)
	if err != nil && !isS3NotFoundError(err) {
		return err
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	s.clearCache()
	return nil
}

func (s *s3FS) copyObjectServerSide(ctx context.Context, srcBucket, srcKey, dstBucket, dstKey string) error {
	copySource := "/" + s3URIEncode(srcBucket, true) + "/" + s3URIEncode(srcKey, false)
	resp, err := s.doRequest(ctx, http.MethodPut, dstBucket, dstKey, nil, nil, 0, s3EmptySHA256, map[string]string{
		"X-Amz-Copy-Source": copySource,
	})
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

func (s *s3FS) deleteKey(ctx context.Context, bucket, key string) error {
	resp, err := s.doRequest(ctx, http.MethodDelete, bucket, key, nil, nil, 0, s3EmptySHA256, nil)
	if err != nil && !isS3NotFoundError(err) {
		return err
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	return nil
}

// Rename moves an object or directory prefix server-side via S3
// CopyObject + DeleteObject.
func (s *s3FS) Rename(oldpath, newpath string) error {
	srcBucket, srcKey := s.splitPath(oldpath)
	dstBucket, dstKey := s.splitPath(newpath)
	if srcBucket == "" || dstBucket == "" {
		return errors.New("cannot rename S3 root")
	}
	if srcKey == "" || dstKey == "" {
		return errors.New("renaming S3 buckets is not supported")
	}
	if srcBucket == dstBucket && srcKey == dstKey {
		return nil
	}

	fi, err := s.Lstat(oldpath)
	if err != nil {
		return err
	}
	ctx := context.Background()

	if !fi.IsDir() {
		if err := s.copyObjectServerSide(ctx, srcBucket, srcKey, dstBucket, dstKey); err != nil {
			return err
		}
		if err := s.deleteKey(ctx, srcBucket, srcKey); err != nil {
			return err
		}
		s.clearCache()
		return nil
	}

	// Directory rename: list all keys under oldPrefix and server-side copy+delete each.
	oldPrefix := strings.TrimSuffix(srcKey, "/") + "/"
	newPrefix := strings.TrimSuffix(dstKey, "/") + "/"
	var keys []string
	var token string
	for {
		q := url.Values{}
		q.Set("list-type", "2")
		q.Set("prefix", oldPrefix)
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.doRequest(ctx, http.MethodGet, srcBucket, "", q, nil, 0, s3EmptySHA256, nil)
		if err != nil {
			return err
		}
		var page s3ListObjectsV2Result
		decErr := xml.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if decErr != nil {
			return decErr
		}
		for _, obj := range page.Contents {
			keys = append(keys, obj.Key)
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}

	for _, k := range keys {
		rel := strings.TrimPrefix(k, oldPrefix)
		if err := s.copyObjectServerSide(ctx, srcBucket, k, dstBucket, newPrefix+rel); err != nil {
			return err
		}
	}
	for _, k := range keys {
		if err := s.deleteKey(ctx, srcBucket, k); err != nil {
			return err
		}
	}
	s.clearCache()
	return nil
}

func (s *s3FS) Readlink(string) (string, error) {
	return "", errors.New("symlinks are not supported on S3")
}

func (s *s3FS) Symlink(string, string) error {
	return errors.New("symlinks are not supported on S3")
}

func (s *s3FS) Chtimes(string, time.Time, time.Time) error {
	// S3 object LastModified is server-assigned.
	return nil
}

// s3DialRequest describes an S3 connection attempt initiated from Quick
// Connect or a saved S3 bookmark.
type s3DialRequest struct {
	Alias         string
	Endpoint      string
	Region        string
	Bucket        string
	Prefix        string
	AccessKeyID   string
	SecretKey     string
	PathStyle     bool
	SkipTLSVerify bool
	Save          bool
}

// s3CredsPromptInfo describes why interactive S3 credentials are requested.
type s3CredsPromptInfo struct {
	Alias       string
	Endpoint    string
	Bucket      string
	AccessKeyID string
	Reason      string
}

// s3CredsReply carries the user's answer from the S3 Credentials popup.
type s3CredsReply struct {
	AccessKeyID string
	SecretKey   string
	Save        bool
	OK          bool
}

type s3ConnectCallbacks struct {
	askCreds func(ctx context.Context, info s3CredsPromptInfo) (s3CredsReply, error)
}

type s3DialFunc func(ctx context.Context, configDir string, store smbCredStore, req s3DialRequest, cb s3ConnectCallbacks) (*s3FS, error)

// dialS3 establishes and validates an S3 connection, resolving saved OS
// keyring secrets and prompting interactively if credentials are missing
// or rejected by the endpoint.
func dialS3(ctx context.Context, configDir string, store smbCredStore, req s3DialRequest, cb s3ConnectCallbacks) (*s3FS, error) {
	ep, err := normalizeS3Endpoint(req.Endpoint)
	if err != nil {
		return nil, err
	}
	reg := normalizeS3Region(req.Region)
	bkt := strings.Trim(strings.TrimSpace(req.Bucket), "/")
	alias := strings.TrimSpace(req.Alias)
	if alias == "" {
		alias = defaultS3Alias(ep, bkt)
	}
	if store == nil {
		store = defaultS3CredStore
	}

	ak := strings.TrimSpace(req.AccessKeyID)
	sk := req.SecretKey
	usedKeyring := false
	if ak != "" && sk == "" {
		if saved, ok := lookupSavedS3Secret(store, ep, ak); ok {
			sk = saved
			usedKeyring = true
		}
	}

	tryConnect := func(accessKey, secret string) (*s3FS, error) {
		sfs, err := newS3FS(alias, ep, reg, bkt, req.Prefix, accessKey, secret, req.PathStyle, req.SkipTLSVerify)
		if err != nil {
			return nil, err
		}
		if _, err := sfs.readDirCtx(ctx, sfs.homeDir); err != nil {
			_ = sfs.Close()
			return nil, err
		}
		return sfs, nil
	}

	wantSave := req.Save

	// If an Access Key ID was saved without a secret in the keyring,
	// prompt right away instead of making a doomed unsigned request.
	if ak != "" && sk == "" && cb.askCreds != nil {
		ans, perr := cb.askCreds(ctx, s3CredsPromptInfo{
			Alias:       alias,
			Endpoint:    ep,
			Bucket:      bkt,
			AccessKeyID: ak,
			Reason:      "Enter Secret Access Key",
		})
		if perr != nil {
			return nil, perr
		}
		if !ans.OK {
			return nil, context.Canceled
		}
		ak = strings.TrimSpace(ans.AccessKeyID)
		sk = ans.SecretKey
		if ans.Save {
			wantSave = true
		}
	}

	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		sfs, err := tryConnect(ak, sk)
		if err == nil {
			if wantSave {
				entry := s3ProfileEntry{
					Name:          alias,
					Endpoint:      ep,
					Region:        reg,
					Bucket:        bkt,
					Prefix:        strings.TrimSpace(req.Prefix),
					AccessKeyID:   ak,
					PathStyle:     req.PathStyle,
					SkipTLSVerify: req.SkipTLSVerify,
				}
				if serr := persistS3Creds(configDir, store, entry, sk); serr != nil {
					sfs.saveWarn = serr.Error()
				}
			}
			return sfs, nil
		}
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			return nil, context.Canceled
		}
		if !isS3AuthError(err) || cb.askCreds == nil || attempt == maxAttempts-1 {
			return nil, err
		}

		reason := err.Error()
		if usedKeyring {
			reason = "Saved secret rejected — re-enter credentials"
			usedKeyring = false
		}
		ans, perr := cb.askCreds(ctx, s3CredsPromptInfo{
			Alias:       alias,
			Endpoint:    ep,
			Bucket:      bkt,
			AccessKeyID: ak,
			Reason:      reason,
		})
		if perr != nil {
			return nil, perr
		}
		if !ans.OK {
			return nil, context.Canceled
		}
		ak = strings.TrimSpace(ans.AccessKeyID)
		sk = ans.SecretKey
		if ans.Save {
			wantSave = true
		}
	}
	return nil, errors.New("S3 authentication failed")
}
