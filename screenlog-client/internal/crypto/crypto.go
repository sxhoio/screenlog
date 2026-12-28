package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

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
