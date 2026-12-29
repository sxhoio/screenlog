package crypto

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSealAndOpenRoundTrip(t *testing.T) {
	master := make([]byte, KeySize)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	dek, err := DeriveDEK(master, "seg-001")
	if err != nil {
		t.Fatal(err)
	}
	msg := bytes.Repeat([]byte("screenlog-secret-frame-"), 1024)
	sealed, err := SealBytes(dek, "seg-001", msg)
	if err != nil {
		t.Fatal(err)
	}
	got, err := OpenBytes(dek, "seg-001", sealed)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("plaintext mismatch")
	}
	// Wrong segment ID must fail AAD authentication.
	if _, err := OpenBytes(dek, "seg-002", sealed); err == nil {
		t.Fatalf("expected AAD failure for wrong segment id")
	}
}

func TestSealOpenAndVerifyFileMultiChunk(t *testing.T) {
	dir := t.TempDir()
	master := make([]byte, KeySize)
	if _, err := rand.Read(master); err != nil {
		t.Fatal(err)
	}
	fp := KeyFingerprint(master)
	if !strings.HasPrefix(fp, "mk-") || len(fp) != 15 {
		t.Fatalf("unexpected key fingerprint %q", fp)
	}
	dek, err := DeriveDEK(master, "seg-multi")
	if err != nil {
		t.Fatal(err)
	}

	// Test empty file, small file, and multi-chunk (>1 MiB) file.
	cases := []struct {
		name string
		size int
	}{
		{"empty", 0},
		{"small", 4096},
		{"exact_chunk", DefaultChunkSize},
		{"multi_chunk", DefaultChunkSize + 12345},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plain := make([]byte, tc.size)
			if tc.size > 0 {
				if _, err := rand.Read(plain); err != nil {
					t.Fatal(err)
				}
			}
			src := filepath.Join(dir, tc.name+".mp4")
			slg := filepath.Join(dir, tc.name+".mp4.slg")
			out := filepath.Join(dir, tc.name+".dec.mp4")
			if err := os.WriteFile(src, plain, 0o600); err != nil {
				t.Fatal(err)
			}
			encRes, err := SealFile(dek, "seg-multi", src, slg)
			if err != nil {
				t.Fatalf("SealFile: %v", err)
			}
			if encRes.PlainBytes != int64(tc.size) {
				t.Fatalf("plain bytes: got %d want %d", encRes.PlainBytes, tc.size)
			}
			if err := VerifySLGHeader(slg); err != nil {
				t.Fatalf("VerifySLGHeader: %v", err)
			}
			vr, err := VerifySLGFile(dek, "seg-multi", slg, encRes.SHA256Plain, encRes.SHA256Cipher)
			if err != nil {
				t.Fatalf("VerifySLGFile: %v", err)
			}
			if vr.SHA256Plain != encRes.SHA256Plain || vr.SHA256Cipher != encRes.SHA256Cipher {
				t.Fatalf("hash mismatch in VerifySLGFile")
			}
			if _, err := OpenFile(dek, "seg-multi", slg, out); err != nil {
				t.Fatalf("OpenFile: %v", err)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, plain) {
				t.Fatalf("decrypted bytes mismatch")
			}
			// Wrong segment ID must fail.
			if _, err := VerifySLGFile(dek, "wrong-seg", slg, "", ""); err == nil {
				t.Fatalf("expected VerifySLGFile failure for wrong segment ID")
			}
			// Wrong cipher SHA must fail.
			if _, err := VerifySLGFile(dek, "seg-multi", slg, encRes.SHA256Plain, "0000"); err == nil {
				t.Fatalf("expected VerifySLGFile failure for wrong cipher SHA")
			}
			// Tamper last byte and expect GCM auth failure.
			raw, _ := os.ReadFile(slg)
			raw[len(raw)-1] ^= 0xff
			tampered := filepath.Join(dir, tc.name+".bad.slg")
			_ = os.WriteFile(tampered, raw, 0o600)
			if _, err := VerifySLGFile(dek, "seg-multi", tampered, "", ""); err == nil {
				t.Fatalf("expected GCM failure on tampered file")
			}
		})
	}
}
