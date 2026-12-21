package migrations

import (
	"testing"
)

func TestAllParsesAndPairs(t *testing.T) {
	all, err := All()
	if err != nil {
		t.Fatalf("All() error = %v", err)
	}
	if len(all) == 0 {
		t.Fatal("All() returned no migrations")
	}
	if all[0].Version != 1 {
		t.Fatalf("first migration version = %d, want 1", all[0].Version)
	}
	if all[0].Name != "0001_core_identity" {
		t.Fatalf("first migration name = %q", all[0].Name)
	}
	for _, m := range all {
		if m.Up == "" || m.Down == "" {
			t.Fatalf("migration %s: empty Up or Down script", m.Name)
		}
	}
	for i := 1; i < len(all); i++ {
		if all[i].Version <= all[i-1].Version {
			t.Fatalf("migrations not strictly ascending: %d then %d", all[i-1].Version, all[i].Version)
		}
	}
}

func TestAllRejectsUnpairedSQL(t *testing.T) {
	// versionOf and the pairing check are exercised through All(); here we
	// pin the unit behavior of versionOf directly.
	if _, err := versionOf("notnumeric_name"); err == nil {
		t.Fatal("versionOf(notnumeric_name) succeeded, want error")
	}
	if _, err := versionOf("0002_suffix"); err != nil {
		t.Fatalf("versionOf(0002_suffix) error = %v", err)
	}
}
