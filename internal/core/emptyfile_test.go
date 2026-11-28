package core

import (
	"path/filepath"
	"testing"

	"seafile-go/internal/store"
)

func TestEmptyFileUsesEmptyID(t *testing.T) {
	st, err := store.NewLocal(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	f := &File{}
	if f.ID() != EmptyID {
		t.Fatalf("empty file id = %s, want EMPTY_SHA1", f.ID())
	}
	if err := SaveFileObject(st, "r", f); err != nil {
		t.Fatal(err)
	}
	if has, _ := st.Has(store.Fs, "r", EmptyID); has {
		t.Fatal("empty files must not be stored as objects")
	}
	got, err := LoadFile(st, "r", EmptyID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 0 || len(got.BlockIDs) != 0 {
		t.Fatalf("empty file = %+v", got)
	}
}
