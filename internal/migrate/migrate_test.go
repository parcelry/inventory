package migrate

import (
	"testing"
	"testing/fstest"

	"github.com/parcelry/inventory/migrations"
)

func TestLoadSortsByVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"0010_b.sql": {Data: []byte("SELECT 2")},
		"0002_a.sql": {Data: []byte("SELECT 1")},
		"README.md":  {Data: []byte("ignored")},
	}
	migs, err := load(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(migs) != 2 || migs[0].version != 2 || migs[1].version != 10 || migs[1].name != "b" {
		t.Fatalf("unexpected: %+v", migs)
	}
}

func TestLoadRejectsDuplicateVersion(t *testing.T) {
	fsys := fstest.MapFS{
		"0003_a.sql": {Data: []byte("SELECT 1")},
		"0003_b.sql": {Data: []byte("SELECT 1")},
	}
	if _, err := load(fsys); err == nil {
		t.Fatal("expected duplicate version error")
	}
}

func TestEmbeddedMigrationsLoad(t *testing.T) {
	migs, err := load(migrations.FS)
	if err != nil {
		t.Fatal(err)
	}
	if len(migs) == 0 {
		t.Fatal("no embedded migrations")
	}
	for i := 1; i < len(migs); i++ {
		if migs[i].version <= migs[i-1].version {
			t.Fatalf("not strictly ascending at %d", migs[i].version)
		}
	}
}
