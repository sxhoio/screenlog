package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/crypto/hkdf"
)

const (
	// Magic identifies ScreenLog encrypted segment files (SLG1).
	Magic = "SLG1"
	// Version is the current envelope format version.
	Version = uint8(1)
	// DefaultChunkSize is 1 MiB plaintext per AES-256-GCM chunk.
	DefaultChunkSize = 1 << 20
	// KeySize is 32 bytes (AES-256).
	KeySize = 32
	// NonceSize is 12 bytes (standard GCM nonce).
	NonceSize = 12
)

// DeriveDEK derives a per-segment 256-bit data encryption key from a master key
// using HKDF-SHA256 scoped to the segment ID.
func DeriveDEK(masterKey []byte, segmentID string) ([]byte, error) {
	if len(masterKey) != KeySize {
		return nil, fmt.Errorf("master key must be %d bytes, got %d", KeySize, len(masterKey))
	}
	r := hkdf.New(sha256.New, masterKey, []byte("screenlog-dek-v1"), []byte(segmentID))
	dek := make([]byte, KeySize)
	if _, err := io.ReadFull(r, dek); err != nil {
		return nil, err
	}
	return dek, nil
}

// SealBytes encrypts plaintext into a single SLG1 chunked AES-256-GCM frame:
// [4B magic][1B ver][4B chunkSize][12B baseNonce][seq_len + ciphertext+tag]...
// Each chunk binds (magic, ver, segmentID, chunkIndex) as AAD.
func SealBytes(dek []byte, segmentID string, plaintext []byte) ([]byte, error) {
	if len(dek) != KeySize {
		return nil, fmt.Errorf("dek must be %d bytes", KeySize)
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	baseNonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(rand.Reader, baseNonce); err != nil {
		return nil, err
	}

	out := make([]byte, 0, 21+len(plaintext)+gcm.Overhead()+4)
	out = append(out, Magic...)
	out = append(out, Version)
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], DefaultChunkSize)
	out = append(out, hdr[:]...)
	out = append(out, baseNonce...)

	for off, idx := 0, uint32(0); off < len(plaintext) || (len(plaintext) == 0 && idx == 0); idx++ {
		end := off + DefaultChunkSize
		if end > len(plaintext) {
			end = len(plaintext)
		}
		nonce := chunkNonce(baseNonce, idx)
		aad := chunkAAD(segmentID, idx)
		ct := gcm.Seal(nil, nonce, plaintext[off:end], aad)
		var lbuf [4]byte
		binary.BigEndian.PutUint32(lbuf[:], uint32(len(ct)))
		out = append(out, lbuf[:]...)
		out = append(out, ct...)
		off = end
		if len(plaintext) == 0 {
			break
		}
	}
	return out, nil
}

// OpenBytes decrypts and authenticates an SLG1 payload produced by SealBytes.
func OpenBytes(dek []byte, segmentID string, sealed []byte) ([]byte, error) {
	if len(dek) != KeySize {
		return nil, fmt.Errorf("dek must be %d bytes", KeySize)
	}
	if len(sealed) < 21 || string(sealed[:4]) != Magic || sealed[4] != Version {
		return nil, errors.New("invalid SLG1 header")
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	baseNonce := sealed[9:21]
	pos := 21
	var plain []byte
	for idx := uint32(0); pos < len(sealed); idx++ {
		if pos+4 > len(sealed) {
			return nil, errors.New("truncated SLG1 chunk length")
		}
		clen := int(binary.BigEndian.Uint32(sealed[pos : pos+4]))
		pos += 4
		if pos+clen > len(sealed) {
			return nil, errors.New("truncated SLG1 chunk payload")
		}
		nonce := chunkNonce(baseNonce, idx)
		aad := chunkAAD(segmentID, idx)
		pt, err := gcm.Open(nil, nonce, sealed[pos:pos+clen], aad)
		if err != nil {
			return nil, fmt.Errorf("chunk %d auth failed: %w", idx, err)
		}
		plain = append(plain, pt...)
		pos += clen
	}
	return plain, nil
}

func chunkNonce(base []byte, idx uint32) []byte {
	n := make([]byte, NonceSize)
	copy(n, base)
	tail := binary.BigEndian.Uint32(n[8:12]) ^ idx
	binary.BigEndian.PutUint32(n[8:12], tail)
	return n
}

func chunkAAD(segmentID string, idx uint32) []byte {
	aad := make([]byte, 0, len(Magic)+1+4+len(segmentID))
	aad = append(aad, Magic...)
	aad = append(aad, Version)
	var ibuf [4]byte
	binary.BigEndian.PutUint32(ibuf[:], idx)
	aad = append(aad, ibuf[:]...)
	aad = append(aad, segmentID...)
	return aad
}

// FileResult reports plaintext and ciphertext sizes and SHA-256 digests from
// streaming SLG1 encryption or verification.
type FileResult struct {
	PlainBytes   int64
	CipherBytes  int64
	SHA256Plain  string
	SHA256Cipher string
}

// KeyFingerprint returns a short non-reversible identifier ("mk-<12hex>") derived
// from masterKey for use in SegmentManifest.KeyID.
func KeyFingerprint(masterKey []byte) string {
	sum := sha256.Sum256(append([]byte("screenlog-key-id-v1:"), masterKey...))
	return "mk-" + hex.EncodeToString(sum[:6])
}

// FileSizeAndSHA256 computes the byte size and lowercase hex SHA-256 of path.
func FileSizeAndSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

// VerifySLGHeader reads the first 21 bytes of path and verifies it begins with
// a valid SLG1 v1 header and plausible chunk size.
func VerifySLGHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var hdr [21]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return fmt.Errorf("invalid SLG1 header: %w", err)
	}
	if string(hdr[:4]) != Magic || hdr[4] != Version {
		return errors.New("invalid SLG1 header magic/version")
	}
	chunkSize := binary.BigEndian.Uint32(hdr[5:9])
	if chunkSize == 0 || chunkSize > 64<<20 {
		return fmt.Errorf("invalid SLG1 chunk size %d", chunkSize)
	}
	return nil
}

// SealFile encrypts srcPath into dstPath atomically using streaming SLG1
// AES-256-GCM chunks and returns plaintext/ciphertext sizes and SHA-256 digests.
func SealFile(dek []byte, segmentID, srcPath, dstPath string) (FileResult, error) {
	var res FileResult
	if len(dek) != KeySize {
		return res, fmt.Errorf("dek must be %d bytes", KeySize)
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return res, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return res, err
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return res, err
	}
	defer in.Close()

	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return res, err
	}
	tmpPath := dstPath + ".tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return res, err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmpPath)
	}

	baseNonce := make([]byte, NonceSize)
	if _, err := io.ReadFull(rand.Reader, baseNonce); err != nil {
		cleanup()
		return res, err
	}

	plainH := sha256.New()
	cipherH := sha256.New()
	w := io.MultiWriter(out, cipherH)

	var hdr [21]byte
	copy(hdr[0:4], Magic)
	hdr[4] = Version
	binary.BigEndian.PutUint32(hdr[5:9], DefaultChunkSize)
	copy(hdr[9:21], baseNonce)
	n, err := w.Write(hdr[:])
	if err != nil {
		cleanup()
		return res, err
	}
	res.CipherBytes += int64(n)

	buf := make([]byte, DefaultChunkSize)
	var lbuf [4]byte
	wroteAny := false
	for idx := uint32(0); ; idx++ {
		rn, rerr := io.ReadFull(in, buf)
		if rn > 0 || (rerr == io.EOF && !wroteAny) {
			wroteAny = true
			chunk := buf[:rn]
			res.PlainBytes += int64(rn)
			_, _ = plainH.Write(chunk)

			nonce := chunkNonce(baseNonce, idx)
			aad := chunkAAD(segmentID, idx)
			ct := gcm.Seal(nil, nonce, chunk, aad)
			binary.BigEndian.PutUint32(lbuf[:], uint32(len(ct)))
			if nw, err := w.Write(lbuf[:]); err != nil {
				cleanup()
				return res, err
			} else {
				res.CipherBytes += int64(nw)
			}
			if nw, err := w.Write(ct); err != nil {
				cleanup()
				return res, err
			} else {
				res.CipherBytes += int64(nw)
			}
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			cleanup()
			return res, rerr
		}
	}

	if err := out.Sync(); err != nil {
		cleanup()
		return res, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	res.SHA256Plain = hex.EncodeToString(plainH.Sum(nil))
	res.SHA256Cipher = hex.EncodeToString(cipherH.Sum(nil))
	return res, nil
}

// OpenFile decrypts and authenticates an SLG1 file into dstPath atomically.
func OpenFile(dek []byte, segmentID, srcPath, dstPath string) (FileResult, error) {
	if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
		return FileResult{}, err
	}
	tmpPath := dstPath + ".tmp"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return FileResult{}, err
	}
	res, err := decryptStream(dek, segmentID, srcPath, out)
	if err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	if err := os.Rename(tmpPath, dstPath); err != nil {
		_ = os.Remove(tmpPath)
		return res, err
	}
	return res, nil
}

// VerifySLGFile streams through an SLG1 file, authenticating every chunk with
// GCM + AAD and verifying optional expected plaintext/ciphertext SHA-256 hashes.
func VerifySLGFile(dek []byte, segmentID, slgPath, expectedPlainSHA, expectedCipherSHA string) (FileResult, error) {
	res, err := decryptStream(dek, segmentID, slgPath, io.Discard)
	if err != nil {
		return res, err
	}
	if expectedCipherSHA != "" && res.SHA256Cipher != expectedCipherSHA {
		return res, fmt.Errorf("cipher sha256 mismatch: got %s, want %s", res.SHA256Cipher, expectedCipherSHA)
	}
	if expectedPlainSHA != "" && res.SHA256Plain != expectedPlainSHA {
		return res, fmt.Errorf("plain sha256 mismatch: got %s, want %s", res.SHA256Plain, expectedPlainSHA)
	}
	return res, nil
}

func decryptStream(dek []byte, segmentID, srcPath string, dst io.Writer) (FileResult, error) {
	var res FileResult
	if len(dek) != KeySize {
		return res, fmt.Errorf("dek must be %d bytes", KeySize)
	}
	in, err := os.Open(srcPath)
	if err != nil {
		return res, err
	}
	defer in.Close()

	cipherH := sha256.New()
	plainH := sha256.New()
	r := io.TeeReader(in, cipherH)

	var hdr [21]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return res, errors.New("invalid SLG1 header")
	}
	if string(hdr[:4]) != Magic || hdr[4] != Version {
		return res, errors.New("invalid SLG1 header")
	}
	chunkSize := binary.BigEndian.Uint32(hdr[5:9])
	if chunkSize == 0 || chunkSize > 64<<20 {
		return res, fmt.Errorf("invalid SLG1 chunk size %d", chunkSize)
	}
	res.CipherBytes += 21
	baseNonce := hdr[9:21]

	block, err := aes.NewCipher(dek)
	if err != nil {
		return res, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return res, err
	}

	var lbuf [4]byte
	var ctBuf []byte
	for idx := uint32(0); ; idx++ {
		_, err := io.ReadFull(r, lbuf[:])
		if err == io.EOF {
			if idx == 0 {
				return res, errors.New("SLG1 payload contains no chunks")
			}
			break
		}
		if err != nil {
			return res, errors.New("truncated SLG1 chunk length")
		}
		res.CipherBytes += 4
		clen := binary.BigEndian.Uint32(lbuf[:])
		if clen < uint32(gcm.Overhead()) || clen > chunkSize+uint32(gcm.Overhead()) {
			return res, fmt.Errorf("invalid SLG1 chunk length %d", clen)
		}
		if cap(ctBuf) < int(clen) {
			ctBuf = make([]byte, clen)
		}
		ct := ctBuf[:clen]
		if _, err := io.ReadFull(r, ct); err != nil {
			return res, errors.New("truncated SLG1 chunk payload")
		}
		res.CipherBytes += int64(clen)
		nonce := chunkNonce(baseNonce, idx)
		aad := chunkAAD(segmentID, idx)
		pt, err := gcm.Open(nil, nonce, ct, aad)
		if err != nil {
			return res, fmt.Errorf("chunk %d auth failed: %w", idx, err)
		}
		res.PlainBytes += int64(len(pt))
		_, _ = plainH.Write(pt)
		if _, err := dst.Write(pt); err != nil {
			return res, err
		}
	}
	res.SHA256Plain = hex.EncodeToString(plainH.Sum(nil))
	res.SHA256Cipher = hex.EncodeToString(cipherH.Sum(nil))
	return res, nil
}
