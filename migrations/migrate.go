// Package migrations holds the embedded SQL migration files for solti-api.
//
// Contract (solti-oss spec §6.1): plain SQL files named
// NNNN_name.up.sql / NNNN_name.down.sql, embedded into the solti-api binary
// via embed.FS and applied automatically at API startup under
// pg_advisory_lock(0x504F54) ("SOTL"); schema_migrations(version, applied_at)
// is the ledger. Migrations are append-only once released: never edit or
// renumber an applied file, add a new NNNN file instead.
package migrations

import (
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

//go:embed *.sql
var files embed.FS

// Migration is one versioned, paired pair of up/down scripts.
type Migration struct {
	Version int64
	Name    string // NNNN_name (without suffix)
	Up      string
	Down    string
}

// All returns the embedded migrations sorted ascending by version.
func All() ([]Migration, error) {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("migrations: read embedded dir: %w", err)
	}
	ups := map[string]string{}
	downs := map[string]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		body, err := files.ReadFile(e.Name())
		if err != nil {
			return nil, fmt.Errorf("migrations: read %s: %w", e.Name(), err)
		}
		base := strings.TrimSuffix(e.Name(), ".sql")
		switch {
		case strings.HasSuffix(base, ".up"):
			ups[base[:len(base)-3]] = string(body)
		case strings.HasSuffix(base, ".down"):
			downs[base[:len(base)-5]] = string(body)
		default:
			return nil, fmt.Errorf("migrations: %s must end in .up.sql or .down.sql", e.Name())
		}
	}
	out := make([]Migration, 0, len(ups))
	for name := range ups {
		version, err := versionOf(name)
		if err != nil {
			return nil, fmt.Errorf("migrations: %s: %w", name, err)
		}
		if _, ok := downs[name]; !ok {
			return nil, fmt.Errorf("migrations: %s has no .down.sql pair", name)
		}
		out = append(out, Migration{Version: version, Name: name, Up: ups[name], Down: downs[name]})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Version < out[j].Version })
	return out, nil
}

// versionOf parses the NNNN prefix of a migration file base name.
func versionOf(name string) (int64, error) {
	prefix := name
	if i := strings.IndexByte(name, '_'); i >= 0 {
		prefix = name[:i]
	}
	v, err := strconv.ParseInt(prefix, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("version prefix %q is not numeric", prefix)
	}
	if v <= 0 {
		return 0, fmt.Errorf("version prefix %q must be positive", prefix)
	}
	return v, nil
}
