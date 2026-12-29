package storage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"screenlog-client/internal/contracts"
)

const (
	defaultS3MultipartThreshold = 5 << 20 // 5 MiB (minimum S3 part size)
	defaultS3PartSize           = 5 << 20 // 5 MiB
)

// S3Config configures an S3-compatible backend (Amazon S3, Cloudflare R2, MinIO).
type S3Config struct {
	Endpoint                string
	Region                  string
	Bucket                  string
	Prefix                  string
	PathStyle               bool
	AccessKeyID             string
	SecretAccessKey         string
	SessionToken            string
	MultipartThresholdBytes int64
	PartSizeBytes           int64
	HTTPClient              *http.Client
	Now                     func() time.Time
}

// S3Backend implements Backend, Verifier, and ResumableBackend using pure Go
// stdlib HTTP + AWS Signature Version 4 (AWS4-HMAC-SHA256).
type S3Backend struct {
	endpoint           *url.URL
	region             string
	bucket             string
	prefix             string
	pathStyle          bool
	accessKeyID        string
	secretAccessKey    string
	sessionToken       string
	multipartThreshold int64
	partSize           int64
	client             *http.Client
	now                func() time.Time
}

// NewS3Backend validates cfg and constructs an S3-compatible storage backend.
func NewS3Backend(cfg S3Config) (*S3Backend, error) {
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, fmt.Errorf("%w: s3 bucket is required", ErrPermanent)
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}
	rawEndpoint := strings.TrimSpace(cfg.Endpoint)
	if rawEndpoint == "" {
		rawEndpoint = fmt.Sprintf("https://s3.%s.amazonaws.com", region)
	}
	u, err := url.Parse(rawEndpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("%w: invalid s3 endpoint %q", ErrPermanent, rawEndpoint)
	}
	prefix := strings.Trim(strings.TrimSpace(cfg.Prefix), "/")
	if prefix == "" {
		prefix = DefaultPrefix
	}
	threshold := cfg.MultipartThresholdBytes
	if threshold <= 0 {
		threshold = defaultS3MultipartThreshold
	}
	partSize := cfg.PartSizeBytes
	if partSize <= 0 {
		partSize = defaultS3PartSize
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &S3Backend{
		endpoint:           u,
		region:             region,
		bucket:             bucket,
		prefix:             prefix,
		pathStyle:          cfg.PathStyle,
		accessKeyID:        strings.TrimSpace(cfg.AccessKeyID),
		secretAccessKey:    strings.TrimSpace(cfg.SecretAccessKey),
		sessionToken:       strings.TrimSpace(cfg.SessionToken),
		multipartThreshold: threshold,
		partSize:           partSize,
		client:             client,
		now:                nowFn,
	}, nil
}

func (b *S3Backend) Name() string { return "s3" }

func (b *S3Backend) requireCreds() error {
	if b.accessKeyID == "" || b.secretAccessKey == "" {
		return fmt.Errorf("%w: missing S3 credentials (set AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY)", ErrAuthRequired)
	}
	return nil
}

// PutSegment encrypt-verified uploads cipherPath and companion manifest to S3.
func (b *S3Backend) PutSegment(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	return b.PutSegmentResumable(ctx, manifest, cipherPath, ResumeHooks{})
}

// PutSegmentResumable uploads using PutObject for regular segments or S3
// Multipart Upload for segments >= multipartThreshold. After upload it performs
// HeadObject verification against byte size and sha256 metadata.
func (b *S3Backend) PutSegmentResumable(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string, hooks ResumeHooks) (string, error) {
	if err := b.requireCreds(); err != nil {
		return "", err
	}
	size, sumHex, err := VerifyCipherFile(cipherPath, manifest.CipherBytes, manifest.SHA256Cipher)
	if err != nil {
		return "", err
	}
	manifest.CipherBytes = size
	manifest.SHA256Cipher = sumHex

	key := ObjectKey(b.prefix, manifest)
	manifest.StorageKey = key

	if size >= b.multipartThreshold {
		if err := b.uploadMultipart(ctx, key, manifest, cipherPath, size, sumHex, hooks); err != nil {
			return "", err
		}
	} else {
		if err := b.putObjectFile(ctx, key, manifest, cipherPath, size, sumHex); err != nil {
			return "", err
		}
	}

	// Verify uploaded object metadata before uploading manifest.
	if err := b.VerifySegment(ctx, key, manifest); err != nil {
		return "", err
	}

	manifestBytes, err := MarshalManifest(manifest)
	if err != nil {
		return "", err
	}
	manifestSum := sha256.Sum256(manifestBytes)
	manifestKey := ManifestObjectKey(key)
	headers := http.Header{
		"Content-Type":           []string{"application/json"},
		"X-Amz-Meta-Segment-Id":  []string{manifest.SegmentID},
		"X-Amz-Meta-Device-Id":   []string{manifest.DeviceID},
		"X-Amz-Checksum-Sha256":  []string{base64.StdEncoding.EncodeToString(manifestSum[:])},
	}
	if err := b.doSimple(ctx, http.MethodPut, manifestKey, nil, manifestBytes, hex.EncodeToString(manifestSum[:]), headers, "PutManifest"); err != nil {
		return "", err
	}
	return key, nil
}

// VerifySegment runs HeadObject and validates content length and stored SHA-256 metadata.
func (b *S3Backend) VerifySegment(ctx context.Context, remoteKey string, manifest contracts.SegmentManifest) error {
	if err := b.requireCreds(); err != nil {
		return err
	}
	reqURL := b.objectURL(remoteKey, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, reqURL, nil)
	if err != nil {
		return err
	}
	b.signRequest(req, emptySHA256)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{Backend: "s3", Op: "HeadObject", Status: resp.StatusCode, Body: string(body)}
	}
	if manifest.CipherBytes > 0 && resp.ContentLength >= 0 && resp.ContentLength != manifest.CipherBytes {
		return fmt.Errorf("%w: s3 content-length mismatch: got %d, want %d", ErrIntegrityFailed, resp.ContentLength, manifest.CipherBytes)
	}
	if gotSHA := strings.TrimSpace(resp.Header.Get("X-Amz-Meta-Sha256-Cipher")); gotSHA != "" && manifest.SHA256Cipher != "" {
		if !strings.EqualFold(gotSHA, manifest.SHA256Cipher) {
			return fmt.Errorf("%w: s3 sha256 metadata mismatch: got %s, want %s", ErrIntegrityFailed, gotSHA, manifest.SHA256Cipher)
		}
	}
	if gotSeg := strings.TrimSpace(resp.Header.Get("X-Amz-Meta-Segment-Id")); gotSeg != "" && manifest.SegmentID != "" && gotSeg != manifest.SegmentID {
		return fmt.Errorf("%w: s3 segment-id metadata mismatch: got %s, want %s", ErrIntegrityFailed, gotSeg, manifest.SegmentID)
	}
	return nil
}

// GetObject downloads remoteKey to dstPath and optionally verifies its SHA-256.
func (b *S3Backend) GetObject(ctx context.Context, remoteKey, wantSHA256 string) ([]byte, error) {
	if err := b.requireCreds(); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.objectURL(remoteKey, nil), nil)
	if err != nil {
		return nil, err
	}
	b.signRequest(req, emptySHA256)
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &HTTPError{Backend: "s3", Op: "GetObject", Status: resp.StatusCode, Body: string(body)}
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if wantSHA256 != "" {
		sum := sha256.Sum256(data)
		got := hex.EncodeToString(sum[:])
		if !strings.EqualFold(got, wantSHA256) {
			return nil, fmt.Errorf("%w: downloaded object sha256 mismatch: got %s, want %s", ErrIntegrityFailed, got, wantSHA256)
		}
	}
	return data, nil
}

// DeleteSegment deletes both the encrypted segment and companion manifest.
func (b *S3Backend) DeleteSegment(ctx context.Context, remoteKey string) error {
	if err := b.requireCreds(); err != nil {
		return err
	}
	for _, k := range []string{remoteKey, ManifestObjectKey(remoteKey)} {
		err := b.doSimple(ctx, http.MethodDelete, k, nil, nil, emptySHA256, nil, "DeleteObject")
		if err != nil && HTTPStatus(err) != http.StatusNotFound {
			return err
		}
	}
	return nil
}

// HealthCheck executes HeadBucket to verify reachability and credentials.
func (b *S3Backend) HealthCheck(ctx context.Context) error {
	if err := b.requireCreds(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, b.bucketURL(nil), nil)
	if err != nil {
		return err
	}
	b.signRequest(req, emptySHA256)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{Backend: "s3", Op: "HeadBucket", Status: resp.StatusCode, Body: string(body)}
	}
	return nil
}

func (b *S3Backend) putObjectFile(ctx context.Context, key string, manifest contracts.SegmentManifest, cipherPath string, size int64, sumHex string) error {
	f, err := os.Open(cipherPath)
	if err != nil {
		return err
	}
	defer f.Close()
	sumBytes, err := hex.DecodeString(sumHex)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.objectURL(key, nil), f)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sumBytes))
	req.Header.Set("X-Amz-Meta-Segment-Id", manifest.SegmentID)
	req.Header.Set("X-Amz-Meta-Device-Id", manifest.DeviceID)
	req.Header.Set("X-Amz-Meta-Sha256-Cipher", sumHex)
	if manifest.SHA256Plain != "" {
		req.Header.Set("X-Amz-Meta-Sha256-Plain", manifest.SHA256Plain)
	}
	if manifest.KeyID != "" {
		req.Header.Set("X-Amz-Meta-Key-Id", manifest.KeyID)
	}
	b.signRequest(req, sumHex)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{Backend: "s3", Op: "PutObject", Status: resp.StatusCode, Body: string(body)}
	}
	return nil
}

type initiateMultipartResult struct {
	UploadID string `xml:"UploadId"`
}

type listPartsResult struct {
	Parts []struct {
		PartNumber int    `xml:"PartNumber"`
		ETag       string `xml:"ETag"`
		Size       int64  `xml:"Size"`
	} `xml:"Part"`
}

type completeMultipartUpload struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (b *S3Backend) uploadMultipart(ctx context.Context, key string, manifest contracts.SegmentManifest, cipherPath string, size int64, sumHex string, hooks ResumeHooks) error {
	uploadID := strings.TrimSpace(hooks.SessionURI)
	existingParts := make(map[int]string)

	if uploadID != "" {
		listed, err := b.listParts(ctx, key, uploadID)
		if err == nil {
			existingParts = listed
		} else if HTTPStatus(err) == http.StatusNotFound {
			uploadID = ""
		} else if IsAuthError(err) {
			return err
		}
	}

	if uploadID == "" {
		q := url.Values{"uploads": {""}}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.objectURL(key, q), nil)
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Amz-Meta-Segment-Id", manifest.SegmentID)
		req.Header.Set("X-Amz-Meta-Device-Id", manifest.DeviceID)
		req.Header.Set("X-Amz-Meta-Sha256-Cipher", sumHex)
		if manifest.SHA256Plain != "" {
			req.Header.Set("X-Amz-Meta-Sha256-Plain", manifest.SHA256Plain)
		}
		if manifest.KeyID != "" {
			req.Header.Set("X-Amz-Meta-Key-Id", manifest.KeyID)
		}
		b.signRequest(req, emptySHA256)
		resp, err := b.client.Do(req)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return &HTTPError{Backend: "s3", Op: "CreateMultipartUpload", Status: resp.StatusCode, Body: string(body)}
		}
		var initRes initiateMultipartResult
		if err := xml.Unmarshal(body, &initRes); err != nil || initRes.UploadID == "" {
			return fmt.Errorf("invalid CreateMultipartUpload response: %w", err)
		}
		uploadID = initRes.UploadID
		if hooks.SaveSessionURI != nil {
			_ = hooks.SaveSessionURI(uploadID)
		}
	}

	f, err := os.Open(cipherPath)
	if err != nil {
		return err
	}
	defer f.Close()

	var completed []completePart
	buf := make([]byte, b.partSize)
	for partNum := 1; ; partNum++ {
		off := int64(partNum-1) * b.partSize
		if off >= size {
			break
		}
		n, rerr := io.ReadFull(f, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return rerr
		}
		if n == 0 {
			break
		}
		if etag, ok := existingParts[partNum]; ok && etag != "" {
			completed = append(completed, completePart{PartNumber: partNum, ETag: etag})
			continue
		}
		part := buf[:n]
		partSum := sha256.Sum256(part)
		partHex := hex.EncodeToString(partSum[:])
		q := url.Values{
			"partNumber": {strconv.Itoa(partNum)},
			"uploadId":   {uploadID},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.objectURL(key, q), bytes.NewReader(part))
		if err != nil {
			return err
		}
		req.ContentLength = int64(len(part))
		req.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(partSum[:]))
		b.signRequest(req, partHex)
		resp, err := b.client.Do(req)
		if err != nil {
			return err
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 {
			return &HTTPError{Backend: "s3", Op: fmt.Sprintf("UploadPart(%d)", partNum), Status: resp.StatusCode, Body: string(respBody)}
		}
		etag := resp.Header.Get("ETag")
		if etag == "" {
			return fmt.Errorf("s3 UploadPart(%d) returned empty ETag", partNum)
		}
		completed = append(completed, completePart{PartNumber: partNum, ETag: etag})
	}

	sort.Slice(completed, func(i, j int) bool { return completed[i].PartNumber < completed[j].PartNumber })
	payload, err := xml.Marshal(completeMultipartUpload{Parts: completed})
	if err != nil {
		return err
	}
	payload = append([]byte(xml.Header), payload...)
	payloadSum := sha256.Sum256(payload)
	q := url.Values{"uploadId": {uploadID}}
	if err := b.doSimple(ctx, http.MethodPost, key, q, payload, hex.EncodeToString(payloadSum[:]), http.Header{
		"Content-Type": []string{"application/xml"},
	}, "CompleteMultipartUpload"); err != nil {
		return err
	}
	if hooks.SaveSessionURI != nil {
		_ = hooks.SaveSessionURI("")
	}
	return nil
}

func (b *S3Backend) listParts(ctx context.Context, key, uploadID string) (map[int]string, error) {
	q := url.Values{"uploadId": {uploadID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.objectURL(key, q), nil)
	if err != nil {
		return nil, err
	}
	b.signRequest(req, emptySHA256)
	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, &HTTPError{Backend: "s3", Op: "ListParts", Status: resp.StatusCode, Body: string(body)}
	}
	var out listPartsResult
	if err := xml.Unmarshal(body, &out); err != nil {
		return nil, err
	}
	parts := make(map[int]string, len(out.Parts))
	for _, p := range out.Parts {
		parts[p.PartNumber] = p.ETag
	}
	return parts, nil
}

func (b *S3Backend) doSimple(ctx context.Context, method, key string, query url.Values, body []byte, payloadSHA string, hdr http.Header, op string) error {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, b.objectURL(key, query), bodyReader)
	if err != nil {
		return err
	}
	if body != nil {
		req.ContentLength = int64(len(body))
	}
	for k, vals := range hdr {
		for _, v := range vals {
			req.Header.Add(k, v)
		}
	}
	b.signRequest(req, payloadSHA)
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{Backend: "s3", Op: op, Status: resp.StatusCode, Body: string(rb)}
	}
	return nil
}

func (b *S3Backend) bucketURL(query url.Values) string {
	u := *b.endpoint
	basePath := strings.TrimRight(u.Path, "/")
	if b.pathStyle {
		u.Path = basePath + "/" + b.bucket
	} else {
		u.Host = b.bucket + "." + u.Host
		if basePath == "" {
			u.Path = "/"
		} else {
			u.Path = basePath
		}
	}
	u.RawQuery = encodeSortedQuery(query)
	return u.String()
}

func (b *S3Backend) objectURL(key string, query url.Values) string {
	u := *b.endpoint
	basePath := strings.TrimRight(u.Path, "/")
	k := strings.TrimPrefix(key, "/")
	if b.pathStyle {
		u.Path = basePath + "/" + b.bucket + "/" + k
	} else {
		u.Host = b.bucket + "." + u.Host
		u.Path = basePath + "/" + k
	}
	u.RawQuery = encodeSortedQuery(query)
	return u.String()
}

const emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// signRequest signs req using AWS Signature Version 4 (AWS4-HMAC-SHA256).
func (b *S3Backend) signRequest(req *http.Request, payloadSHA256 string) {
	ts := b.now().UTC()
	amzDate := ts.Format("20060102T150405Z")
	dateStamp := ts.Format("20060102")

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadSHA256)
	if b.sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", b.sessionToken)
	}
	host := req.URL.Host
	req.Host = host

	// Canonical headers: host + x-amz-* + content-type + content-length (if non-empty).
	hdrMap := make(map[string]string)
	hdrMap["host"] = host
	for k, vals := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "content-type" {
			cleaned := make([]string, 0, len(vals))
			for _, v := range vals {
				cleaned = append(cleaned, strings.Join(strings.Fields(strings.TrimSpace(v)), " "))
			}
			hdrMap[lk] = strings.Join(cleaned, ",")
		}
	}
	keys := make([]string, 0, len(hdrMap))
	for k := range hdrMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var canonHeaders strings.Builder
	for _, k := range keys {
		canonHeaders.WriteString(k)
		canonHeaders.WriteByte(':')
		canonHeaders.WriteString(hdrMap[k])
		canonHeaders.WriteByte('\n')
	}
	signedHeaders := strings.Join(keys, ";")

	canonURI := awsCanonicalURI(req.URL.Path)
	canonQuery := awsCanonicalQuery(req.URL.Query())
	canonicalReq := strings.Join([]string{
		req.Method,
		canonURI,
		canonQuery,
		canonHeaders.String(),
		signedHeaders,
		payloadSHA256,
	}, "\n")

	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, b.region)
	canonHash := sha256.Sum256([]byte(canonicalReq))
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		amzDate,
		scope,
		hex.EncodeToString(canonHash[:]),
	}, "\n")

	sigKey := deriveSigningKey(b.secretAccessKey, dateStamp, b.region, "s3")
	sig := hex.EncodeToString(hmacSHA256(sigKey, stringToSign))
	authHeader := fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		b.accessKeyID, scope, signedHeaders, sig)
	req.Header.Set("Authorization", authHeader)
}

func deriveSigningKey(secret, dateStamp, region, service string) []byte {
	kDate := hmacSHA256([]byte("AWS4"+secret), dateStamp)
	kRegion := hmacSHA256(kDate, region)
	kService := hmacSHA256(kRegion, service)
	return hmacSHA256(kService, "aws4_request")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write([]byte(data))
	return m.Sum(nil)
}

func awsCanonicalURI(p string) string {
	if p == "" {
		return "/"
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = awsPercentEncode(s)
	}
	out := strings.Join(segs, "/")
	if !strings.HasPrefix(out, "/") {
		out = "/" + out
	}
	return out
}

func awsCanonicalQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	type kv struct{ k, v string }
	var pairs []kv
	for k, vals := range q {
		ek := awsPercentEncode(k)
		for _, v := range vals {
			pairs = append(pairs, kv{ek, awsPercentEncode(v)})
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].k != pairs[j].k {
			return pairs[i].k < pairs[j].k
		}
		return pairs[i].v < pairs[j].v
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.k + "=" + p.v
	}
	return strings.Join(parts, "&")
}

func encodeSortedQuery(q url.Values) string {
	if len(q) == 0 {
		return ""
	}
	return awsCanonicalQuery(q)
}

func awsPercentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
