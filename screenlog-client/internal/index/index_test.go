package index

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenSchemaAndCJKTokenizer(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "index.db")
	db, err := Open(context.Background(), dbPath)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer db.Close()

	toks := TokenizeForFTS("屏幕录制 AES-256")
	for _, want := range []string{"屏幕", "幕录", "录制", "aes", "256"} {
		if !strings.Contains(toks, want) {
			t.Fatalf("expected token %q in %q", want, toks)
		}
	}
}
