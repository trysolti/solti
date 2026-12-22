package solticli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestParseBakeImageArgs(t *testing.T) {
	opts, err := ParseBakeImageArgs([]string{
		"--cloud", "gcp", "--region", "us-central1", "--var", "machine_type=e2-standard-2", "--var", "k=v", "--pin",
	})
	if err != nil {
		t.Fatalf("ParseBakeImageArgs error = %v", err)
	}
	if opts.Cloud != "gcp" || opts.Region != "us-central1" || !opts.Pin {
		t.Fatalf("opts = %+v", opts)
	}
	if opts.Vars["machine_type"] != "e2-standard-2" || opts.Vars["k"] != "v" {
		t.Fatalf("vars = %+v", opts.Vars)
	}
	if _, err := ParseBakeImageArgs([]string{"--var", "nodelimiter"}); err == nil {
		t.Fatal("malformed --var accepted, want error")
	}
}

func TestRunBakeImageRequiresProjectFromConfig(t *testing.T) {
	opts, err := ParseBakeImageArgs([]string{"--cloud", "gcp", "--region", "us-central1"})
	if err != nil {
		t.Fatalf("parse error = %v", err)
	}
	t.Setenv("SOLTI_DATABASE_URL", "postgres://x/y")
	// No deployment.cloud/project_id anywhere: bake must refuse rather
	// than guess (§7.4: parameterized project, never hard-coded).
	if _, err := RunBakeImage(context.Background(), opts); err == nil {
		t.Fatal("bake without config project succeeded, want error")
	}
}

func TestPinImageWritesFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := PinImage("gcp", "us-central1", "solti-worker-1.0.0", "projects/p/global/images/family/solti-worker-1.0.0"); err != nil {
		t.Fatalf("PinImage error = %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(home, ".solti", "image-pin.json"))
	if err != nil {
		t.Fatalf("read pin file: %v", err)
	}
	var doc map[string]string
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("pin file json: %v", err)
	}
	if doc["image_ref"] == "" || doc["cloud"] != "gcp" {
		t.Fatalf("pin doc = %v", doc)
	}
	st, err := os.Stat(filepath.Join(home, ".solti", "image-pin.json"))
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("pin file mode = %v, want 0600", st.Mode().Perm())
	}
	if _, err := os.Stat(filepath.Join(home, ".solti")); err != nil {
		t.Fatalf("pin dir: %v", err)
	}
}
