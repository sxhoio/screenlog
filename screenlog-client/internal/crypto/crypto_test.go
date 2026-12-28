package crypto

import (
	"bytes"
	"crypto/rand"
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
