package bootstrap

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
)

func TestLoadOrCreateInstanceIDPersistsAndRecovers(t *testing.T) {
	dir := t.TempDir()

	id1, err := loadOrCreateInstanceID(dir)
	if err != nil {
		t.Fatalf("first loadOrCreateInstanceID: %v", err)
	}
	if _, err := uuid.Parse(id1); err != nil {
		t.Fatalf("invalid generated uuid %q: %v", id1, err)
	}

	id2, err := loadOrCreateInstanceID(dir)
	if err != nil {
		t.Fatalf("second loadOrCreateInstanceID: %v", err)
	}
	if id2 != id1 {
		t.Fatalf("expected persisted instance id %q, got %q", id1, id2)
	}

	// Corrupt the file and verify it regenerates a valid UUID.
	if err := os.WriteFile(filepath.Join(dir, ".instance_id"), []byte("not-a-uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id3, err := loadOrCreateInstanceID(dir)
	if err != nil {
		t.Fatalf("recovery loadOrCreateInstanceID: %v", err)
	}
	if _, err := uuid.Parse(id3); err != nil {
		t.Fatalf("invalid recovered uuid %q: %v", id3, err)
	}
	if id3 == id1 {
		t.Fatalf("expected new uuid after corruption, got same %q", id3)
	}
}
