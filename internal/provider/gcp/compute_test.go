package gcp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/registry"
	"github.com/solti-oss/solti/internal/provider/storage"
)

func newFixture(t *testing.T, handle func(w http.ResponseWriter, r *http.Request) bool) (*Compute, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handle != nil && handle(w, r) {
			return
		}
		http.Error(w, `{"error":{"code":500,"message":"unhandled fixture path "+`+"`"+`"+r.URL.Path}}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	c := &Compute{
		ProjectID:    "proj-test",
		HTTP:         http.DefaultClient,
		base:         srv.URL,
		pollInterval: time.Millisecond,
	}
	return c, srv
}

func TestComputeProvisionContract(t *testing.T) {
	var insertBody map[string]any
	insertCalls := 0
	opPolls := 0
	c, _ := newFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/projects/proj-test/zones/us-central1-a/instances":
			insertCalls++
			body, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(body, &insertBody); err != nil {
				t.Fatalf("insert body decode: %v", err)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"op-insert","status":"RUNNING"}`))
			return true
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/proj-test/zones/us-central1-a/operations/op-insert"):
			opPolls++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"op-insert","status":"DONE"}`))
			return true
		case r.Method == http.MethodGet && r.URL.Path == "/projects/proj-test/zones/us-central1-a/instances/solti-sess-1":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"solti-sess-1","id":"123456789012345678","status":"RUNNING","zone":"projects/p/zones/us-central1-a"}`))
			return true
		}
		return false
	})

	startupScript := "#!/bin/bash\necho solti\n"
	ref, err := c.Provision(context.Background(), compute.VMSpec{
		SessionID: "sess-1",
		Name:      "solti-sess-1",
		Region:    "us-central1",
		Zone:      "us-central1-a",
		Size:      compute.VMSize{Family: "e2-small"},
		Spot:      true,
		DiskGB:    50,
		ImageRef:  "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64",
		UserData:  []byte(startupScript),
		Labels:    map[string]string{"env": "test"},
	})
	if err != nil {
		t.Fatalf("Provision error = %v", err)
	}
	if ref.Provider != compute.GCP || ref.ProviderID != "solti-sess-1" || ref.Zone != "us-central1-a" {
		t.Fatalf("ref = %+v", ref)
	}
	// §7.2: the provisioning record carries the METADATA-SERVER instance
	// id (what the VM self-reports) alongside the name.
	if ref.MetadataID != "123456789012345678" {
		t.Fatalf("ref.MetadataID = %q, want the numeric instance id", ref.MetadataID)
	}
	if insertCalls != 1 || opPolls != 1 {
		t.Fatalf("insert=%d polls=%d", insertCalls, opPolls)
	}
	if insertBody["name"] != "solti-sess-1" {
		t.Fatalf("insert name = %v", insertBody["name"])
	}
	if insertBody["machineType"] != "zones/us-central1-a/machineTypes/e2-small" {
		t.Fatalf("machineType = %v", insertBody["machineType"])
	}
	sched, _ := insertBody["scheduling"].(map[string]any)
	if sched["preemptible"] != true || sched["provisioningModel"] != "SPOT" || sched["automaticRestart"] != false {
		t.Fatalf("spot scheduling = %v", sched)
	}
	// §7.2: user-data flows ONLY through the startup-script metadata.
	meta, _ := insertBody["metadata"].(map[string]any)
	items, _ := meta["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("metadata items = %v", items)
	}
	item := items[0].(map[string]any)
	if item["key"] != "startup-script" || item["value"] != startupScript {
		t.Fatalf("startup-script item = %v", item)
	}
	// Workers get NO attached cloud identity (§3/B-3).
	if _, has := insertBody["serviceAccounts"]; has {
		t.Fatal("insert body carries serviceAccounts; worker VMs must have no attached identity")
	}
	// G-PROV: no port 22 anywhere — the insert body opens no firewall and
	// carries no sshKeys metadata.
	if strings.Contains(string(bodyDump(t, insertBody)), "sshKeys") {
		t.Fatal("insert body carries sshKeys")
	}
	labels, _ := insertBody["labels"].(map[string]any)
	if labels["solti_managed"] != "true" || labels["solti_session"] != "sess-1" || labels["env"] != "test" {
		t.Fatalf("labels = %v", labels)
	}
	disks, _ := insertBody["disks"].([]any)
	d0 := disks[0].(map[string]any)
	init := d0["initializeParams"].(map[string]any)
	if init["sourceImage"] != "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64" || init["diskSizeGb"] != float64(50) {
		t.Fatalf("disk init params = %v", init)
	}
	if d0["autoDelete"] != true {
		t.Fatal("boot disk must auto-delete with the VM")
	}
	// Egress-only ephemeral external IP; no ingress rule is created by us.
	nics, _ := insertBody["networkInterfaces"].([]any)
	nic := nics[0].(map[string]any)
	if nic["network"] != "global/networks/default" {
		t.Fatalf("network = %v", nic["network"])
	}
}

func bodyDump(t *testing.T, v any) []byte {
	t.Helper()
	b, _ := json.Marshal(v)
	return b
}

func TestComputeStatusMapping(t *testing.T) {
	c, _ := newFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/instances/solti-sess-1") {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"solti-sess-1","status":"RUNNING","zone":"projects/p/zones/us-central1-a"}`))
			return true
		}
		return false
	})
	state, err := c.Status(context.Background(), compute.VMRef{Provider: compute.GCP, ProviderID: "solti-sess-1", Zone: "us-central1-a"})
	if err != nil || state != compute.StateRunning {
		t.Fatalf("Status = %v, %v", state, err)
	}

	c2, _ := newFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/instances/gone") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
			return true
		}
		return false
	})
	state, err = c2.Status(context.Background(), compute.VMRef{ProviderID: "gone", Zone: "us-central1-a"})
	if !errors.Is(err, compute.ErrVMNotFound) {
		t.Fatalf("missing VM error = %v, want ErrVMNotFound", err)
	}
	_ = state
}

func TestComputeTeardownIdempotent(t *testing.T) {
	deleteCalls := 0
	c, _ := newFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/instances/solti-sess-1"):
			deleteCalls++
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"op-del","status":"RUNNING"}`))
			return true
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/op-del"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"op-del","status":"DONE"}`))
			return true
		case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/instances/already-gone"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
			return true
		}
		return false
	})
	if err := c.Teardown(context.Background(), compute.VMRef{ProviderID: "solti-sess-1", Zone: "us-central1-a"}); err != nil {
		t.Fatalf("Teardown error = %v", err)
	}
	if deleteCalls != 1 {
		t.Fatalf("delete calls = %d", deleteCalls)
	}
	// Idempotent (§3.2): already-deleted must succeed.
	for i := 0; i < 2; i++ {
		if err := c.Teardown(context.Background(), compute.VMRef{ProviderID: "already-gone", Zone: "us-central1-a"}); err != nil {
			t.Fatalf("idempotent Teardown error = %v", err)
		}
	}
}

func TestComputeListOrphansAndZones(t *testing.T) {
	var listFilter string
	c, _ := newFixture(t, func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.HasPrefix(r.URL.Path, "/projects/proj-test/aggregated/instances"):
			listFilter = r.URL.Query().Get("filter")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"items":{
				"https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a":{"instances":[{"name":"orphan-1","status":"RUNNING"}]},
				"https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-b":{"instances":[]},
				"https://www.googleapis.com/compute/v1/projects/p/zones/us-east1-c":{"instances":[{"name":"orphan-2","status":"RUNNING"}]}
			}}`))
			return true
		case strings.HasPrefix(r.URL.Path, "/projects/proj-test/zones"):
			if _, ok := r.URL.Query()["pageToken"]; !ok && strings.Contains(r.URL.Path, "/projects/proj-test/zones") && !strings.Contains(r.URL.Path, "instances") {
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"items":[{"name":"us-central1-a","region":"projects/p/regions/us-central1"},{"name":"us-central1-b","region":"projects/p/regions/us-central1"},{"name":"us-east1-a","region":"projects/p/regions/us-east1"}]}`))
				return true
			}
		}
		return false
	})
	refs, err := c.ListOrphans(context.Background(), map[string]string{"solti_session": "sess-9"})
	if err != nil {
		t.Fatalf("ListOrphans error = %v", err)
	}
	if !strings.Contains(listFilter, "labels.solti_managed=\"true\"") || !strings.Contains(listFilter, "labels.solti_session=\"sess-9\"") {
		t.Fatalf("filter = %q", listFilter)
	}
	if len(refs) != 2 {
		t.Fatalf("orphans = %+v", refs)
	}
	zones, err := c.ListZones(context.Background(), "us-central1")
	if err != nil {
		t.Fatalf("ListZones error = %v", err)
	}
	if len(zones) != 2 || zones[0] != "us-central1-a" || zones[1] != "us-central1-b" {
		t.Fatalf("zones = %v", zones)
	}
}

func TestComputeStockImage(t *testing.T) {
	b := &Baker{ProjectID: "proj-test"}
	ref, err := b.StockImage(context.Background(), "us-central1")
	if err != nil {
		t.Fatalf("StockImage error = %v", err)
	}
	if !strings.Contains(ref, "ubuntu-2404-lts-amd64") {
		t.Fatalf("stock ref = %q", ref)
	}
}

func TestBakerPackerArgsUseConfigProject(t *testing.T) {
	b := &Baker{ProjectID: "my-live-project"}
	var gotArgs []string
	b.RunPacker = func(_ context.Context, args []string) error {
		gotArgs = args
		return nil
	}
	ref, err := b.Bake(context.Background(), compute.BakeRequest{
		Region:    "us-central1",
		ProjectID: "", // falls back to the deployment's project
		Family:    "solti-worker-1.2.3",
		Vars:      map[string]string{"machine_type": "e2-standard-2"},
	})
	if err != nil {
		t.Fatalf("Bake error = %v", err)
	}
	joined := strings.Join(gotArgs, " ")
	if !strings.Contains(joined, "-var project=my-live-project") {
		t.Fatalf("packer args = %q (project must come from config, never hard-coded)", joined)
	}
	if !strings.Contains(joined, "-var region=us-central1") || !strings.Contains(joined, "-var image_family=solti-worker-1.2.3") || !strings.Contains(joined, "-var machine_type=e2-standard-2") {
		t.Fatalf("packer args = %q", joined)
	}
	if !strings.Contains(joined, "deploy/packer/gcp.pkr.hcl") {
		t.Fatalf("packer template missing from args: %q", joined)
	}
	if ref != "projects/my-live-project/global/images/family/solti-worker-1.2.3" {
		t.Fatalf("baked ref = %q", ref)
	}
}

func TestBakerBakeMissingPacker(t *testing.T) {
	// execPacker must surface a clear error when the packer binary is
	// missing (bake is a real packer exec, not a stub success).
	err := execPacker(context.Background(), []string{"solti-nonexistent-packer-tool-xyz", "build"})
	if err == nil {
		t.Fatal("execPacker with missing binary succeeded, want clear error")
	}
}

// --- storage fixtures ---

func TestStorageEnsureWorkspaceCreatesBucket(t *testing.T) {
	var calls []string
	s := &Storage{
		ProjectID: "proj-test",
		Prefix:    "solti-workspaces",
		HTTP:      http.DefaultClient,
		base: fixture(t, func(w http.ResponseWriter, r *http.Request) bool {
			calls = append(calls, r.Method+" "+r.URL.Path)
			switch {
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/b/solti-workspaces-proj-test"):
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"code":404,"message":"notFound"}}`))
				return true
			case r.Method == http.MethodPost && r.URL.Path == "/b":
				if r.URL.Query().Get("project") != "proj-test" {
					t.Errorf("create bucket project = %q", r.URL.Query().Get("project"))
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"name":"solti-workspaces-proj-test"}`))
				return true
			}
			return false
		}),
		signer: &fixtureSigner{email: "sa@proj.iam.gserviceaccount.com"},
	}
	loc, err := s.EnsureWorkspace(context.Background(), "proj-test")
	if err != nil {
		t.Fatalf("EnsureWorkspace error = %v", err)
	}
	if loc.Bucket != "solti-workspaces-proj-test" || loc.Prefix != "solti-workspaces/proj-test" {
		t.Fatalf("location = %+v", loc)
	}
	if len(calls) < 2 {
		t.Fatalf("calls = %v", calls)
	}
}

func TestStoragePresignUsesV4Shape(t *testing.T) {
	s := &Storage{
		ProjectID: "proj-test",
		Prefix:    "ws",
		HTTP:      http.DefaultClient,
		base:      fixture(t, nil),
		signer:    &fixtureSigner{email: "sa@proj.iam.gserviceaccount.com"},
	}
	loc := storage.Location{Bucket: "bkt", Prefix: "ws/p1"}
	urlStr, err := s.PresignGet(context.Background(), loc, "sessions/s1/chat.jsonl", time.Hour)
	if err != nil {
		t.Fatalf("PresignGet error = %v", err)
	}
	if !strings.HasPrefix(urlStr, "https://storage.googleapis.com/storage/v1/b/bkt/o/sessions%2Fs1%2Fchat.jsonl?") {
		t.Fatalf("url = %q", urlStr)
	}
	for _, q := range []string{"X-Goog-Algorithm=GOOG4-RSA-SHA256", "X-Goog-Credential=sa%40proj.iam.gserviceaccount.com%2F", "X-Goog-Signature="} {
		if !strings.Contains(urlStr, q) {
			t.Fatalf("url missing %q: %q", q, urlStr)
		}
	}
	if !strings.Contains(urlStr, "X-Goog-Credential=sa%40proj.iam.gserviceaccount.com%2F2026") || !strings.Contains(urlStr, "%2Fauto%2Fstorage%2Fgoog4_request") {
		t.Fatalf("credential scope malformed: %q", urlStr)
	}
}

func TestStoragePresignUnsupportedWithoutSigner(t *testing.T) {
	s := &Storage{ProjectID: "p", HTTP: http.DefaultClient, base: fixture(t, nil), signer: &fixtureSigner{email: ""}}
	_, err := s.PresignGet(context.Background(), storage.Location{Bucket: "b"}, "k", time.Hour)
	if !errors.Is(err, storage.ErrPresignUnsupported) {
		t.Fatalf("error = %v, want ErrPresignUnsupported", err)
	}
}

func TestStorageDeletePrefix(t *testing.T) {
	var deletes []string
	s := &Storage{
		ProjectID: "p",
		HTTP:      http.DefaultClient,
		base: fixture(t, func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/o") && r.URL.Query().Get("prefix") != "" {
				// The JSON API respects the prefix filter; the fixture does
				// too (only matching objects come back).
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"items":[{"name":"ws/p1/a.jsonl"},{"name":"ws/p1/sub/b.json"}]}`))
				return true
			}
			if r.Method == http.MethodDelete {
				deletes = append(deletes, r.URL.Path)
				w.WriteHeader(http.StatusNoContent)
				return true
			}
			return false
		}),
		signer: &fixtureSigner{email: "x@y"},
	}
	err := s.DeletePrefix(context.Background(), storage.Location{Bucket: "bkt"}, "ws/p1")
	if err != nil {
		t.Fatalf("DeletePrefix error = %v", err)
	}
	if len(deletes) != 2 {
		t.Fatalf("deletes = %v (must not touch other/)", deletes)
	}
}

// --- registry fixtures ---

func TestRegistryResolve(t *testing.T) {
	r := &Registry{ProjectID: "proj", Region: "us-central1", Repository: "solti/sessions"}
	got, err := r.Resolve(context.Background(), "", "solti-agent", "abc123")
	if err != nil {
		t.Fatalf("Resolve error = %v", err)
	}
	want := "us-central1-docker.pkg.dev/proj/solti/sessions/solti-agent:abc123"
	if got != want {
		t.Fatalf("resolve = %q, want %q", got, want)
	}
	if r.Name() != "gar" {
		t.Fatalf("name = %q", r.Name())
	}
	if _, err := r.Resolve(context.Background(), "", "", ""); err == nil {
		t.Fatal("resolve with empty image succeeded, want error")
	}
}

func TestRegistryPullCredentialsTTLBounded(t *testing.T) {
	r := &Registry{ProjectID: "proj", Region: "us-central1", Repository: "repo",
		TokenSource: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fixture-token", Expiry: time.Now().Add(55 * time.Minute)})}
	creds, err := r.PullCredentials(context.Background(), "scope")
	if err != nil {
		t.Fatalf("PullCredentials error = %v", err)
	}
	if creds.Username != "oauth2accesstoken" || creds.Password != "fixture-token" {
		t.Fatalf("creds = %+v", creds)
	}
	if creds.Registry != "us-central1-docker.pkg.dev" {
		t.Fatalf("registry host = %q", creds.Registry)
	}
	if creds.ExpiresAt.After(time.Now().Add(registry.PullCredsTTL + time.Minute)) {
		t.Fatalf("pull creds TTL exceeds §3.4 bound: %v", creds.ExpiresAt)
	}
}

// --- test helpers ---

type fixtureSigner struct{ email string }

func (f *fixtureSigner) identityEmail() string { return f.email }
func (f *fixtureSigner) sign(_ context.Context, payload []byte) ([]byte, error) {
	// Deterministic fixture signature for shape checks.
	sum := sha256.Sum256(payload)
	return sum[:], nil
}

func fixture(t *testing.T, handle func(w http.ResponseWriter, r *http.Request) bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handle != nil && handle(w, r) {
			return
		}
		http.Error(w, `{"error":{"code":500,"message":"unhandled"}}`, http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}
