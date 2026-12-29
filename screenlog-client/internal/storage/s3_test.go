package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"screenlog-client/internal/contracts"
	"screenlog-client/internal/crypto"
)

// fakeS3Server is a lightweight in-memory S3-compatible HTTP server that
// validates AWS SigV4 (AWS4-HMAC-SHA256) signatures and supports HeadBucket,
// PutObject, HeadObject, GetObject, DeleteObject, and Multipart Upload.
type fakeS3Server struct {
	mu          sync.Mutex
	accessKey   string
	secretKey   string
	region      string
	bucket      string
	objects     map[string]fakeS3Obj
	multiparts  map[string]*fakeS3MP
	mpSeq       int
	failAuth    bool
	failPart    int // if >0, fail UploadPart(failPart) once with 503
	corruptHead bool
	requests    []string
	server      *httptest.Server
}

type fakeS3Obj struct {
	data    []byte
	headers http.Header
}

type fakeS3MP struct {
	key     string
	headers http.Header
	parts   map[int]fakeS3Part
}

type fakeS3Part struct {
	data []byte
	etag string
}

func newFakeS3Server(t *testing.T, accessKey, secretKey, region, bucket string) *fakeS3Server {
	t.Helper()
	fs := &fakeS3Server{
		accessKey:  accessKey,
		secretKey:  secretKey,
		region:     region,
		bucket:     bucket,
		objects:    make(map[string]fakeS3Obj),
		multiparts: make(map[string]*fakeS3MP),
	}
	fs.server = httptest.NewServer(http.HandlerFunc(fs.handle))
	t.Cleanup(fs.server.Close)
	return fs
}

func (f *fakeS3Server) verifySigV4(r *http.Request, body []byte) error {
	auth := r.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") {
		return errors.New("missing AWS4-HMAC-SHA256 auth header")
	}
	fields := make(map[string]string)
	for _, part := range strings.Split(strings.TrimPrefix(auth, "AWS4-HMAC-SHA256 "), ",") {
		part = strings.TrimSpace(part)
		if idx := strings.IndexByte(part, '='); idx > 0 {
			fields[part[:idx]] = part[idx+1:]
		}
	}
	credParts := strings.Split(fields["Credential"], "/")
	if len(credParts) != 5 || credParts[0] != f.accessKey || credParts[2] != f.region || credParts[3] != "s3" {
		return errors.New("invalid credential scope")
	}
	dateStamp := credParts[1]
	amzDate := r.Header.Get("X-Amz-Date")
	signedHeaders := fields["SignedHeaders"]
	gotSig := fields["Signature"]

	payloadSum := sha256.Sum256(body)
	payloadHex := hex.EncodeToString(payloadSum[:])
	if r.Header.Get("X-Amz-Content-Sha256") != payloadHex {
		return fmt.Errorf("payload sha256 mismatch: header=%s body=%s", r.Header.Get("X-Amz-Content-Sha256"), payloadHex)
	}

	var canonHeaders strings.Builder
	for _, h := range strings.Split(signedHeaders, ";") {
		var val string
		if h == "host" {
			val = r.Host
		} else {
			val = strings.Join(strings.Fields(strings.TrimSpace(r.Header.Get(h))), " ")
		}
		canonHeaders.WriteString(h)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(val)
		canonHeaders.WriteByte('\n')
	}
	canonReq := strings.Join([]string{
		r.Method,
		awsCanonicalURI(r.URL.Path),
		awsCanonicalQuery(r.URL.Query()),
		canonHeaders.String(),
		signedHeaders,
		payloadHex,
	}, "\n")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, f.region)
	ch := sha256.Sum256([]byte(canonReq))
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(ch[:])}, "\n")
	sigKey := deriveSigningKey(f.secretKey, dateStamp, f.region, "s3")
	wantSig := hex.EncodeToString(hmacSHA256(sigKey, sts))
	if gotSig != wantSig {
		return fmt.Errorf("signature mismatch: got=%s want=%s", gotSig, wantSig)
	}
	return nil
}

func (f *fakeS3Server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	defer f.mu.Unlock()

	f.requests = append(f.requests, r.Method+" "+r.URL.RequestURI())
	if f.failAuth {
		http.Error(w, "AccessDenied", http.StatusForbidden)
		return
	}
	if err := f.verifySigV4(r, body); err != nil {
		http.Error(w, "SignatureDoesNotMatch: "+err.Error(), http.StatusForbidden)
		return
	}

	prefix := "/" + f.bucket
	if r.URL.Path == prefix || r.URL.Path == prefix+"/" {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
	}
	if !strings.HasPrefix(r.URL.Path, prefix+"/") {
		http.Error(w, "NoSuchBucket", http.StatusNotFound)
		return
	}
	key := strings.TrimPrefix(r.URL.Path, prefix+"/")
	q := r.URL.Query()

	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.mpSeq++
		uid := fmt.Sprintf("mp-%d", f.mpSeq)
		hdr := make(http.Header)
		for k, vals := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") {
				hdr[k] = append([]string(nil), vals...)
			}
		}
		f.multiparts[uid] = &fakeS3MP{key: key, headers: hdr, parts: make(map[int]fakeS3Part)}
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><InitiateMultipartUploadResult><Bucket>%s</Bucket><Key>%s</Key><UploadId>%s</UploadId></InitiateMultipartUploadResult>`, f.bucket, key, uid)

	case r.Method == http.MethodGet && q.Get("uploadId") != "":
		mp, ok := f.multiparts[q.Get("uploadId")]
		if !ok {
			http.Error(w, "NoSuchUpload", http.StatusNotFound)
			return
		}
		var nums []int
		for n := range mp.parts {
			nums = append(nums, n)
		}
		sort.Ints(nums)
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListPartsResult>`)
		for _, n := range nums {
			p := mp.parts[n]
			fmt.Fprintf(&b, `<Part><PartNumber>%d</PartNumber><ETag>%s</ETag><Size>%d</Size></Part>`, n, p.etag, len(p.data))
		}
		b.WriteString(`</ListPartsResult>`)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, b.String())

	case r.Method == http.MethodPut && q.Get("uploadId") != "" && q.Get("partNumber") != "":
		mp, ok := f.multiparts[q.Get("uploadId")]
		if !ok {
			http.Error(w, "NoSuchUpload", http.StatusNotFound)
			return
		}
		pn, _ := strconv.Atoi(q.Get("partNumber"))
		if f.failPart > 0 && pn == f.failPart {
			f.failPart = 0
			http.Error(w, "ServiceUnavailable", http.StatusServiceUnavailable)
			return
		}
		sum := sha256.Sum256(body)
		etag := `"` + hex.EncodeToString(sum[:8]) + `"`
		mp.parts[pn] = fakeS3Part{data: body, etag: etag}
		w.Header().Set("ETag", etag)
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodPost && q.Get("uploadId") != "":
		uid := q.Get("uploadId")
		mp, ok := f.multiparts[uid]
		if !ok {
			http.Error(w, "NoSuchUpload", http.StatusNotFound)
			return
		}
		var req completeMultipartUpload
		if err := xml.Unmarshal(body, &req); err != nil {
			http.Error(w, "MalformedXML", http.StatusBadRequest)
			return
		}
		var combined []byte
		for _, p := range req.Parts {
			sp, ok := mp.parts[p.PartNumber]
			if !ok || sp.etag != p.ETag {
				http.Error(w, "InvalidPart", http.StatusBadRequest)
				return
			}
			combined = append(combined, sp.data...)
		}
		f.objects[key] = fakeS3Obj{data: combined, headers: mp.headers}
		delete(f.multiparts, uid)
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUploadResult><Key>%s</Key></CompleteMultipartUploadResult>`, key)

	case r.Method == http.MethodPut:
		hdr := make(http.Header)
		for k, vals := range r.Header {
			if strings.HasPrefix(strings.ToLower(k), "x-amz-meta-") {
				hdr[k] = append([]string(nil), vals...)
			}
		}
		sum := sha256.Sum256(body)
		hdr.Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
		f.objects[key] = fakeS3Obj{data: body, headers: hdr}
		w.Header().Set("ETag", hdr.Get("ETag"))
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodHead:
		obj, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for k, vals := range obj.headers {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		if f.corruptHead {
			w.Header().Set("X-Amz-Meta-Sha256-Cipher", "deadbeef")
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		w.WriteHeader(http.StatusOK)

	case r.Method == http.MethodGet:
		obj, ok := f.objects[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		for k, vals := range obj.headers {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(obj.data)))
		_, _ = w.Write(obj.data)

	case r.Method == http.MethodDelete:
		delete(f.objects, key)
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

func TestS3BackendPutVerifyGetDeleteWithSigV4(t *testing.T) {
	ctx := context.Background()
	fs := newFakeS3Server(t, "AKIATESTKEY", "SECRETTESTKEY123", "us-west-2", "screenlog-test")

	b, err := NewS3Backend(S3Config{
		Endpoint:        fs.server.URL,
		Region:          "us-west-2",
		Bucket:          "screenlog-test",
		Prefix:          "screenlog/v1",
		PathStyle:       true,
		AccessKeyID:     "AKIATESTKEY",
		SecretAccessKey: "SECRETTESTKEY123",
	})
	if err != nil {
		t.Fatal(err)
	}

	if err := b.HealthCheck(ctx); err != nil {
		t.Fatalf("HealthCheck: %v", err)
	}

	dir := t.TempDir()
	plain := bytes.Repeat([]byte("S3-PLAINTEXT-MUST-NOT-LEAK"), 512)
	masterKey, slgPath, manifest := makeTestSegment(t, dir, "seg-s3-1", plain)

	key, err := b.PutSegment(ctx, manifest, slgPath)
	if err != nil {
		t.Fatalf("PutSegment: %v", err)
	}
	if err := b.VerifySegment(ctx, key, manifest); err != nil {
		t.Fatalf("VerifySegment: %v", err)
	}

	// Ensure server received only SLG1 ciphertext and companion manifest without plaintext.
	raw, err := b.GetObject(ctx, key, manifest.SHA256Cipher)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	if bytes.Contains(raw, []byte("S3-PLAINTEXT-MUST-NOT-LEAK")) {
		t.Fatal("S3 object leaked plaintext")
	}
	dek, _ := crypto.DeriveDEK(masterKey, manifest.SegmentID)
	gotPlain, err := crypto.OpenBytes(dek, manifest.SegmentID, raw)
	if err != nil {
		t.Fatalf("OpenBytes downloaded S3 object: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatal("decrypted S3 object mismatch")
	}

	// Corrupted HeadObject metadata must fail VerifySegment.
	fs.mu.Lock()
	fs.corruptHead = true
	fs.mu.Unlock()
	if err := b.VerifySegment(ctx, key, manifest); !errors.Is(err, ErrIntegrityFailed) {
		t.Fatalf("expected ErrIntegrityFailed, got %v", err)
	}
	fs.mu.Lock()
	fs.corruptHead = false
	fs.mu.Unlock()

	// Auth failure must classify as ErrAuthRequired.
	fs.mu.Lock()
	fs.failAuth = true
	fs.mu.Unlock()
	if err := b.HealthCheck(ctx); !IsAuthError(err) {
		t.Fatalf("expected IsAuthError on 403, got %v", err)
	}
	fs.mu.Lock()
	fs.failAuth = false
	fs.mu.Unlock()

	// Delete removes both object and manifest.
	if err := b.DeleteSegment(ctx, key); err != nil {
		t.Fatalf("DeleteSegment: %v", err)
	}
	fs.mu.Lock()
	_, segExists := fs.objects[key]
	_, manExists := fs.objects[ManifestObjectKey(key)]
	fs.mu.Unlock()
	if segExists || manExists {
		t.Fatalf("expected both segment and manifest deleted (seg=%v man=%v)", segExists, manExists)
	}
}

func TestS3BackendMultipartResume(t *testing.T) {
	ctx := context.Background()
	fs := newFakeS3Server(t, "AKIAMULTIPART", "SECRETMULTIPART", "auto", "screenlog-mp")

	b, err := NewS3Backend(S3Config{
		Endpoint:                fs.server.URL,
		Region:                  "auto",
		Bucket:                  "screenlog-mp",
		PathStyle:               true,
		AccessKeyID:             "AKIAMULTIPART",
		SecretAccessKey:         "SECRETMULTIPART",
		MultipartThresholdBytes: 1024, // force multipart for small test payload
		PartSizeBytes:           2048,
	})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	plain := bytes.Repeat([]byte("MULTIPART-CHUNK-DATA-"), 350) // ~7.3 KiB -> 4 parts
	masterKey, slgPath, manifest := makeTestSegment(t, dir, "seg-s3-mp-1", plain)

	var savedUploadID string
	fs.mu.Lock()
	fs.failPart = 3 // fail part 3 once to verify resume via ListParts
	fs.mu.Unlock()

	_, err = b.PutSegmentResumable(ctx, manifest, slgPath, ResumeHooks{
		SaveSessionURI: func(uri string) error {
			savedUploadID = uri
			return nil
		},
	})
	if err == nil {
		t.Fatal("expected first attempt to fail at part 3")
	}
	if savedUploadID == "" {
		t.Fatal("expected multipart uploadId to be persisted")
	}

	// Retry resumes from savedUploadID, skips parts 1 & 2, uploads 3 & 4, and completes.
	key, err := b.PutSegmentResumable(ctx, manifest, slgPath, ResumeHooks{
		SessionURI: savedUploadID,
		SaveSessionURI: func(uri string) error {
			savedUploadID = uri
			return nil
		},
	})
	if err != nil {
		t.Fatalf("resume PutSegmentResumable: %v", err)
	}
	if savedUploadID != "" {
		t.Fatalf("expected uploadId cleared on completion, got %q", savedUploadID)
	}

	raw, err := b.GetObject(ctx, key, manifest.SHA256Cipher)
	if err != nil {
		t.Fatalf("GetObject: %v", err)
	}
	dek, _ := crypto.DeriveDEK(masterKey, manifest.SegmentID)
	gotPlain, err := crypto.OpenBytes(dek, manifest.SegmentID, raw)
	if err != nil {
		t.Fatalf("OpenBytes: %v", err)
	}
	if !bytes.Equal(gotPlain, plain) {
		t.Fatal("multipart resumed plaintext mismatch")
	}
	// Verify ListParts was used on resume.
	fs.mu.Lock()
	reqs := append([]string(nil), fs.requests...)
	fs.mu.Unlock()
	sawListParts := false
	for _, rq := range reqs {
		if strings.HasPrefix(rq, "GET ") && strings.Contains(rq, "uploadId=") {
			sawListParts = true
		}
	}
	if !sawListParts {
		t.Fatalf("expected GET ListParts on multipart resume, requests=%v", reqs)
	}
	_ = filepath.Base(slgPath)
}

func TestBuildBackendFromConfigS3AndGDrive(t *testing.T) {
	t.Setenv("TEST_S3_AK", "ak")
	t.Setenv("TEST_S3_SK", "sk")
	b, err := NewS3Backend(S3Config{
		Endpoint:        "http://127.0.0.1:9000",
		Bucket:          "b",
		PathStyle:       true,
		AccessKeyID:     os.Getenv("TEST_S3_AK"),
		SecretAccessKey: os.Getenv("TEST_S3_SK"),
	})
	if err != nil || b.Name() != "s3" {
		t.Fatalf("unexpected s3 backend: %v %v", b, err)
	}
	if _, err := NewGDriveBackend(GDriveConfig{}); !IsAuthError(err) {
		t.Fatalf("expected ErrAuthRequired when GDrive client_id is empty, got %v", err)
	}
	_ = contracts.SegmentManifest{}
}
