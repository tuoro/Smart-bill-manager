package localstorage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/tuoro/smart-bill-manager/apps/api/internal/domain"
)

func TestStoreExistsChecksRegularObjectsAndRejectsTraversal(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	staged, err := store.Stage(ctx, bytes.NewReader([]byte("synthetic object")), 1024)
	if err != nil {
		t.Fatal(err)
	}
	key := "tenants/synthetic-tenant/documents/synthetic/object"
	if err := store.Commit(ctx, staged, key); err != nil {
		t.Fatal(err)
	}
	exists, err := store.Exists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("exists = %v, error = %v", exists, err)
	}
	exists, err = store.Exists(ctx, "tenants/synthetic-tenant/documents/missing")
	if err != nil || exists {
		t.Fatalf("missing exists = %v, error = %v", exists, err)
	}
	if _, err := store.Exists(ctx, "../outside"); !errors.Is(err, domain.ErrInvalidInput) {
		t.Fatalf("traversal error = %v", err)
	}
	link := filepath.Join(store.root, "objects", "synthetic-link")
	if err := os.Symlink(filepath.Join(store.root, "objects", key), link); err != nil {
		t.Fatal(err)
	}
	exists, err = store.Exists(ctx, "synthetic-link")
	if err != nil || exists {
		t.Fatalf("symlink exists = %v, error = %v", exists, err)
	}
}
