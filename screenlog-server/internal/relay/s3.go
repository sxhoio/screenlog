package relay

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

	"screenlog-server/internal/contracts"
)

const (
	defaultS3MultipartThreshold = 5 << 20
	defaultS3PartSize           = 5 << 20
	emptySHA256                 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// S3Config configures forwarding opaque ciphertext to S3/R2/MinIO.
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

// S3Forwarder uploads ciphertext segments via AWS SigV4 (PutObject or Multipart).
type S3Forwarder struct {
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

// NewS3Forwarder validates cfg and returns an S3Forwarder.
func NewS3Forwarder(cfg S3Config) (*S3Forwarder, error) {
	bucket := strings.TrimSpace(cfg.Bucket)
	if bucket == "" {
		return nil, errors.New("s3 relay requires bucket")
	}
	region := defaultStr(cfg.Region, "us-east-1")
	rawEndpoint := defaultStr(cfg.Endpoint, fmt.Sprintf("https://s3.%s.amazonaws.com", region))
	u, err := url.Parse(rawEndpoint)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("invalid s3 endpoint %q", rawEndpoint)
	}
	prefix := strings.Trim(defaultStr(cfg.Prefix, DefaultPrefix), "/")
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
	return &S3Forwarder{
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

func (f *S3Forwarder) Name() string { return "s3" }

// Forward uploads cipherPath and companion manifest to S3, then verifies with HeadObject.
func (f *S3Forwarder) Forward(ctx context.Context, manifest contracts.SegmentManifest, cipherPath string) (string, error) {
	if f.accessKeyID == "" || f.secretAccessKey == "" {
		return "", fmt.Errorf("%w: missing S3 credentials (AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY)", ErrAuthRequired)
	}
	size, sumHex, err := fileSizeAndSHA256(cipherPath)
	if err != nil {
		return "", err
	}
	if manifest.SHA256Cipher != "" && !strings.EqualFold(sumHex, manifest.SHA256Cipher) {
		return "", fmt.Errorf("s3 relay local sha256 mismatch: got %s, want %s", sumHex, manifest.SHA256Cipher)
	}
	manifest.CipherBytes = size
	manifest.SHA256Cipher = sumHex
	key := ObjectKey(f.prefix, manifest)
	manifest.StorageKey = key

	if size >= f.multipartThreshold {
		if err := f.uploadMultipart(ctx, key, manifest, cipherPath, size, sumHex); err != nil {
			return "", err
		}
	} else {
		if err := f.putObjectFile(ctx, key, manifest, cipherPath, size, sumHex); err != nil {
			return "", err
		}
	}
	if err := f.verifyHead(ctx, key, size, sumHex); err != nil {
		return "", err
	}
	mBytes, err := marshalManifest(manifest)
	if err == nil {
		mSum := sha256.Sum256(mBytes)
		_ = f.doSimple(ctx, http.MethodPut, ManifestObjectKey(key), nil, mBytes, hex.EncodeToString(mSum[:]), http.Header{
			"Content-Type":          []string{"application/json"},
			"X-Amz-Checksum-Sha256": []string{base64.StdEncoding.EncodeToString(mSum[:])},
		}, "PutManifest")
	}
	return key, nil
}

func (f *S3Forwarder) putObjectFile(ctx context.Context, key string, manifest contracts.SegmentManifest, cipherPath string, size int64, sumHex string) error {
	file, err := os.Open(cipherPath)
	if err != nil {
		return err
	}
	defer file.Close()
	sumBytes, _ := hex.DecodeString(sumHex)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, f.objectURL(key, nil), file)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(sumBytes))
	req.Header.Set("X-Amz-Meta-Segment-Id", manifest.SegmentID)
	req.Header.Set("X-Amz-Meta-Device-Id", manifest.DeviceID)
	req.Header.Set("X-Amz-Meta-Sha256-Cipher", sumHex)
	f.signRequest(req, sumHex)
	resp, err := f.client.Do(req)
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

type initMultipartRes struct {
	UploadID string `xml:"UploadId"`
}

type completeMultipartReq struct {
	XMLName xml.Name       `xml:"CompleteMultipartUpload"`
	Parts   []completePart `xml:"Part"`
}

type completePart struct {
	PartNumber int    `xml:"PartNumber"`
	ETag       string `xml:"ETag"`
}

func (f *S3Forwarder) uploadMultipart(ctx context.Context, key string, manifest contracts.SegmentManifest, cipherPath string, size int64, sumHex string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.objectURL(key, url.Values{"uploads": {""}}), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Amz-Meta-Segment-Id", manifest.SegmentID)
	req.Header.Set("X-Amz-Meta-Device-Id", manifest.DeviceID)
	req.Header.Set("X-Amz-Meta-Sha256-Cipher", sumHex)
	f.signRequest(req, emptySHA256)
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		return &HTTPError{Backend: "s3", Op: "CreateMultipartUpload", Status: resp.StatusCode, Body: string(body)}
	}
	var initRes initMultipartRes
	if err := xml.Unmarshal(body, &initRes); err != nil || initRes.UploadID == "" {
		return fmt.Errorf("invalid s3 multipart init response: %w", err)
	}

	file, err := os.Open(cipherPath)
	if err != nil {
		return err
	}
	defer file.Close()

	var completed []completePart
	buf := make([]byte, f.partSize)
	for partNum := 1; ; partNum++ {
		if int64(partNum-1)*f.partSize >= size {
			break
		}
		n, rerr := io.ReadFull(file, buf)
		if rerr != nil && !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrUnexpectedEOF) {
			return rerr
		}
		if n == 0 {
			break
		}
		part := buf[:n]
		pSum := sha256.Sum256(part)
		q := url.Values{"partNumber": {strconv.Itoa(partNum)}, "uploadId": {initRes.UploadID}}
		pReq, err := http.NewRequestWithContext(ctx, http.MethodPut, f.objectURL(key, q), bytes.NewReader(part))
		if err != nil {
			return err
		}
		pReq.ContentLength = int64(len(part))
		pReq.Header.Set("X-Amz-Checksum-Sha256", base64.StdEncoding.EncodeToString(pSum[:]))
		f.signRequest(pReq, hex.EncodeToString(pSum[:]))
		pResp, err := f.client.Do(pReq)
		if err != nil {
			return err
		}
		rb, _ := io.ReadAll(io.LimitReader(pResp.Body, 4096))
		_ = pResp.Body.Close()
		if pResp.StatusCode >= 300 {
			return &HTTPError{Backend: "s3", Op: fmt.Sprintf("UploadPart(%d)", partNum), Status: pResp.StatusCode, Body: string(rb)}
		}
		etag := pResp.Header.Get("ETag")
		if etag == "" {
			return fmt.Errorf("s3 UploadPart(%d) returned empty ETag", partNum)
		}
		completed = append(completed, completePart{PartNumber: partNum, ETag: etag})
	}
	payload, err := xml.Marshal(completeMultipartReq{Parts: completed})
	if err != nil {
		return err
	}
	payload = append([]byte(xml.Header), payload...)
	pSum := sha256.Sum256(payload)
	return f.doSimple(ctx, http.MethodPost, key, url.Values{"uploadId": {initRes.UploadID}}, payload, hex.EncodeToString(pSum[:]), http.Header{
		"Content-Type": []string{"application/xml"},
	}, "CompleteMultipartUpload")
}

func (f *S3Forwarder) verifyHead(ctx context.Context, key string, wantSize int64, wantSHA string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, f.objectURL(key, nil), nil)
	if err != nil {
		return err
	}
	f.signRequest(req, emptySHA256)
	resp, err := f.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return &HTTPError{Backend: "s3", Op: "HeadObject", Status: resp.StatusCode, Body: string(body)}
	}
	if wantSize > 0 && resp.ContentLength >= 0 && resp.ContentLength != wantSize {
		return fmt.Errorf("s3 content-length mismatch: got %d, want %d", resp.ContentLength, wantSize)
	}
	if got := strings.TrimSpace(resp.Header.Get("X-Amz-Meta-Sha256-Cipher")); got != "" && !strings.EqualFold(got, wantSHA) {
		return fmt.Errorf("s3 sha256 metadata mismatch: got %s, want %s", got, wantSHA)
	}
	return nil
}

func (f *S3Forwarder) doSimple(ctx context.Context, method, key string, query url.Values, body []byte, payloadSHA string, hdr http.Header, op string) error {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, f.objectURL(key, query), r)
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
	f.signRequest(req, payloadSHA)
	resp, err := f.client.Do(req)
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

func (f *S3Forwarder) objectURL(key string, query url.Values) string {
	u := *f.endpoint
	base := strings.TrimRight(u.Path, "/")
	k := strings.TrimPrefix(key, "/")
	if f.pathStyle {
		u.Path = base + "/" + f.bucket + "/" + k
	} else {
		u.Host = f.bucket + "." + u.Host
		u.Path = base + "/" + k
	}
	u.RawQuery = awsCanonicalQuery(query)
	return u.String()
}

func (f *S3Forwarder) signRequest(req *http.Request, payloadSHA string) {
	ts := f.now().UTC()
	amzDate := ts.Format("20060102T150405Z")
	dateStamp := ts.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadSHA)
	if f.sessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", f.sessionToken)
	}
	host := req.URL.Host
	req.Host = host

	hdrMap := map[string]string{"host": host}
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
	var canonHdr strings.Builder
	for _, k := range keys {
		canonHdr.WriteString(k)
		canonHdr.WriteByte(':')
		canonHdr.WriteString(hdrMap[k])
		canonHdr.WriteByte('\n')
	}
	signedHdr := strings.Join(keys, ";")
	canonReq := strings.Join([]string{
		req.Method,
		awsCanonicalURI(req.URL.Path),
		awsCanonicalQuery(req.URL.Query()),
		canonHdr.String(),
		signedHdr,
		payloadSHA,
	}, "\n")
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, f.region)
	ch := sha256.Sum256([]byte(canonReq))
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(ch[:])}, "\n")
	kDate := hmacSHA256([]byte("AWS4"+f.secretAccessKey), dateStamp)
	kReg := hmacSHA256(kDate, f.region)
	kSvc := hmacSHA256(kReg, "s3")
	kSign := hmacSHA256(kSvc, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(kSign, sts))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		f.accessKeyID, scope, signedHdr, sig))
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
