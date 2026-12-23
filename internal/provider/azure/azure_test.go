// Contract tests for the Azure provider (solti-oss spec §3.2/§3.3/§7.4,
// G-PROV: azure exercised via contract tests, now joined by the capped
// live e2e (tools/live-e2e-azure.sh) after the deployment SP gained
// RG-scoped Contributor/Network Contributor on scarcity-e2e-rg).
// The httptest fakes verify the ARM/Blob request SHAPES (spot priority,
// no password auth, throwaway-key-only SSH, no managed identity,
// per-session NIC, tags) and the OAuth / SAS flows against hand-built
// token servers.
package azure

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// testCompute wires an ARM fake + AAD fake; the handler receives the
// Compute so ARM async URLs can be built against the live test server.
func testCompute(t *testing.T, handler func(c *Compute, w http.ResponseWriter, r *http.Request)) (*Compute, *tokenServer) {
	t.Helper()
	spEnv(t) // the ARM fake authenticates via the fake AAD (client credentials)
	c, err := NewCompute("sub-111", "rg-solti", "eastus", "/subscriptions/sub-111/resourceGroups/rg-solti/providers/Microsoft.Network/virtualNetworks/vnet/subnets/solti-workers")
	if err != nil {
		t.Fatalf("NewCompute: %v", err)
	}
	c.Tokens = NewTokenProvider()
	c.Tokens.now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	toks := newTokenServer(t)
	c.Tokens.aadHost = toks.aad.URL
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler(c, w, r)
	}))
	t.Cleanup(srv.Close)
	c.armBase = srv.URL
	c.HTTPClient = srv.Client()
	c.pollInterval = time.Millisecond
	return c, toks
}

// tokenServer is the fake AAD: client-credentials grants succeed, the
// issued token is checked by the ARM fake.
type tokenServer struct {
	aad    *httptest.Server
	issued int
	mu     sync.Mutex
	secret string
	token  string
	expiry time.Time
}

func newTokenServer(t *testing.T) *tokenServer {
	t.Helper()
	ts := &tokenServer{
		secret: "sp-secret",
		token:  "aad-token-abc",
		expiry: time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC),
	}
	ts.aad = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		scope := r.PostForm.Get("scope")
		if scope != armScope && scope != blobOAuthResource {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_scope"})
			return
		}
		if r.PostForm.Get("grant_type") != "client_credentials" ||
			r.PostForm.Get("client_id") != "sp-client" ||
			r.PostForm.Get("client_secret") != ts.secret {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		if !strings.Contains(r.URL.Path, "/oauth2/v2.0/token") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		ts.mu.Lock()
		ts.issued++
		ts.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": ts.token,
			"expires_in":   3599,
		})
	}))
	t.Cleanup(ts.aad.Close)
	return ts
}

func spEnv(t *testing.T) {
	t.Helper()
	t.Setenv("AZURE_TENANT_ID", "tenant-9")
	t.Setenv("AZURE_CLIENT_ID", "sp-client")
	t.Setenv("AZURE_CLIENT_SECRET", "sp-secret")
}

func clearSPEnv(t *testing.T) {
	t.Helper()
	os.Unsetenv("AZURE_TENANT_ID")
	os.Unsetenv("AZURE_CLIENT_ID")
	os.Unsetenv("AZURE_CLIENT_SECRET")
}

func TestTokenProviderClientCredentials(t *testing.T) {
	clearSPEnv(t)
	spEnv(t)
	tp := NewTokenProvider()
	srv := newTokenServer(t)
	tp.aadHost = srv.aad.URL
	tp.now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	tok, err := tp.ARMToken(context.Background())
	if err != nil {
		t.Fatalf("ARMToken: %v", err)
	}
	if tok != "aad-token-abc" {
		t.Fatalf("token = %q", tok)
	}
	// Second call must hit the cache (no new grant).
	if _, err := tp.ARMToken(context.Background()); err != nil {
		t.Fatalf("ARMToken (cached): %v", err)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.issued != 1 {
		t.Fatalf("grants issued = %d, want 1 (token caching)", srv.issued)
	}
}

func TestTokenProviderManagedIdentity(t *testing.T) {
	clearSPEnv(t)
	tp := NewTokenProvider()
	var sawIMDS bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/metadata/identity/oauth2/token" || r.Header.Get("Metadata") != "true" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("resource") != "https://management.azure.com" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		sawIMDS = true
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "msi-token",
			"expires_on":   fmt.Sprint(time.Date(2026, 12, 23, 13, 0, 0, 0, time.UTC).Unix()),
		})
	}))
	defer srv.Close()
	tp.imds = srv.URL
	tok, err := tp.ARMToken(context.Background())
	if err != nil {
		t.Fatalf("ARMToken (IMDS): %v", err)
	}
	if tok != "msi-token" || !sawIMDS {
		t.Fatalf("token = %q sawIMDS = %v", tok, sawIMDS)
	}
}

func TestTokenProviderExhausted(t *testing.T) {
	clearSPEnv(t)
	tp := NewTokenProvider()
	tp.imds = "http://127.0.0.1:1" // closed port
	if _, err := tp.ARMToken(context.Background()); err == nil {
		t.Fatal("exhausted identity chain must fail closed")
	}
}

func TestProvisionSpotVMShape(t *testing.T) {
	var nicBody, vmBody map[string]any
	var nicPut, vmPut bool
	asyncPath := "/async/ops/1"
	c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, asyncPath) && r.Header.Get("Authorization") != "Bearer aad-token-abc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "Microsoft.Network/networkInterfaces/solti-s-1-nic"):
			if err := json.NewDecoder(r.Body).Decode(&nicBody); err != nil {
				t.Errorf("decode NIC body: %v", err)
			}
			nicPut = true
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+asyncPath)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, asyncPath):
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "Succeeded"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "Microsoft.Compute/virtualMachines/solti-s-1"):
			if err := json.NewDecoder(r.Body).Decode(&vmBody); err != nil {
				t.Errorf("decode VM body: %v", err)
			}
			vmPut = true
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+asyncPath)
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "Microsoft.Compute/virtualMachines/solti-s-1") && strings.Contains(r.URL.RawQuery, apiVersion):
			w.Write([]byte(`{"name":"solti-s-1","properties":{"vmId":"d290f1ee-6c54-4b01-90e6-d701748f0851","provisioningState":"Succeeded"}}`))
		default:
			t.Errorf("unexpected ARM call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})
	spec := compute.VMSpec{
		SessionID: "sess-1",
		Name:      "solti-s-1",
		Region:    "eastus",
		Zone:      "1",
		Size:      compute.VMSize{Family: "Standard_D2s_v3"},
		Spot:      true,
		DiskGB:    30,
		ImageRef:  "Canonical:ubuntu-24_04-lts:server:latest",
		UserData:  []byte("#cloud-config\nruncmd: []\n"),
		Labels:    map[string]string{"solti_cron_session": "cron-1"},
	}
	ref, err := c.Provision(context.Background(), spec)
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if !nicPut || !vmPut {
		t.Fatalf("NIC put=%v VM put=%v", nicPut, vmPut)
	}
	if ref.ProviderID != "solti-s-1" || ref.MetadataID != "d290f1ee-6c54-4b01-90e6-d701748f0851" {
		t.Fatalf("ref = %+v (metadata id binding requires vmId)", ref)
	}

	// NIC shape: per-session NIC in the deployment subnet, no public IP,
	// managed tags.
	nicProps := nicBody["properties"].(map[string]any)
	ipcfg := nicProps["ipConfigurations"].([]any)[0].(map[string]any)
	ipProps := ipcfg["properties"].(map[string]any)
	if ipProps["subnet"].(map[string]any)["id"] != c.SubnetID {
		t.Fatalf("NIC subnet = %v", ipProps["subnet"])
	}
	if ipProps["publicIPAddress"] != nil {
		t.Fatal("NIC must not attach a public IP (outbound-only §7.2)")
	}
	nicTags := toStringMap(nicBody["tags"])
	if nicTags["solti_managed"] != "true" || nicTags["solti_session"] != "sess-1" || nicTags["solti_cron_session"] != "cron-1" {
		t.Fatalf("NIC tags = %v", nicTags)
	}

	// VM shape: spot priority + delete eviction, throwaway-key-only SSH
	// (no password, no private material), no identity,
	// delete-on-delete disk, customData base64.
	vmProps := vmBody["properties"].(map[string]any)
	if vmProps["priority"] != "Spot" || vmProps["evictionPolicy"] != "Delete" {
		t.Fatalf("spot model: %v %v", vmProps["priority"], vmProps["evictionPolicy"])
	}
	osProfile := vmProps["osProfile"].(map[string]any)
	linux := osProfile["linuxConfiguration"].(map[string]any)
	if linux["disablePasswordAuthentication"] != true {
		t.Fatal("password auth must be disabled")
	}
	// ARM rejects a Linux osProfile with NO auth method (live-proven),
	// so exactly ONE throwaway ed25519 public key must be present — the
	// private side never exists, and port 22 has no inbound route (no
	// public IP, no NSG allow rule). Pin the least-privileged shape.
	sshKeys, ok := linux["ssh"].(map[string]any)["publicKeys"].([]any)
	if !ok || len(sshKeys) != 1 {
		t.Fatalf("linuxConfiguration must carry exactly one throwaway ssh public key: %v", linux["ssh"])
	}
	key := sshKeys[0].(map[string]any)
	if key["path"] != "/home/solti/.ssh/authorized_keys" || !strings.HasPrefix(key["keyData"].(string), "ssh-ed25519 ") {
		t.Fatalf("throwaway ssh key = %v", key)
	}
	// Structural guarantee that ONLY a public key is ever sent: the
	// OpenSSH blob must decode to exactly type-string + 32 bytes (a
	// 64-byte second field would be an ed25519 PRIVATE key — a real bug
	// the live API rejected once; never re-introduce it).
	blob, err := base64.StdEncoding.DecodeString(strings.Fields(key["keyData"].(string))[1])
	if err != nil {
		t.Fatalf("keyData base64: %v", err)
	}
	if len(blob) != 4+11+4+32 {
		t.Fatalf("ssh blob must be exactly ed25519 public-key sized (51 bytes), got %d", len(blob))
	}
	if string(blob[4:15]) != "ssh-ed25519" || binary.BigEndian.Uint32(blob[15:19]) != 32 {
		t.Fatalf("ssh blob fields = %x", blob[:19])
	}
	if _, hasIdentity := vmBody["identity"]; hasIdentity {
		t.Fatal("VM must carry no managed identity (workers get no cloud identity)")
	}
	osDisk := vmProps["storageProfile"].(map[string]any)["osDisk"].(map[string]any)
	if osDisk["deleteOption"] != "Delete" || osDisk["diskSizeGB"] != float64(30) {
		t.Fatalf("osDisk = %v", osDisk)
	}
	img := vmProps["storageProfile"].(map[string]any)["imageReference"].(map[string]any)
	if img["publisher"] != "Canonical" || img["offer"] != "ubuntu-24_04-lts" {
		t.Fatalf("imageReference = %v", img)
	}
	customData := osProfile["customData"].(string)
	decoded, err := base64.StdEncoding.DecodeString(customData)
	if err != nil || !strings.Contains(string(decoded), "#cloud-config") {
		t.Fatalf("customData = %q (%v)", customData, err)
	}
	if vmBody["location"] != "eastus" {
		t.Fatalf("location = %v", vmBody["location"])
	}
	vmTags := toStringMap(vmBody["tags"])
	if vmTags["solti_managed"] != "true" {
		t.Fatalf("VM tags = %v", vmTags)
	}
	if vmProps["hardwareProfile"].(map[string]any)["vmSize"] != "Standard_D2s_v3" {
		t.Fatal("vmSize mismatch")
	}
}

func TestProvisionImageIDReference(t *testing.T) {
	var img map[string]any
	c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "networkInterfaces/"):
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+"/async/1")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/async/1"):
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "Succeeded"})
		case r.Method == http.MethodPut && strings.Contains(r.URL.Path, "virtualMachines/"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			img = body["properties"].(map[string]any)["storageProfile"].(map[string]any)["imageReference"].(map[string]any)
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+"/async/1")
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "virtualMachines/"):
			w.Write([]byte(`{"properties":{"vmId":"vmid-2","provisioningState":"Succeeded"}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	_, err := c.Provision(context.Background(), compute.VMSpec{
		SessionID: "s", Name: "solti-s-2", Region: "eastus",
		Size: compute.VMSize{Family: "Standard_D2s_v3"}, Spot: true, DiskGB: 30,
		ImageRef: "/subscriptions/sub-111/resourceGroups/rg-solti/providers/Microsoft.Compute/images/solti-worker-1",
		UserData: []byte("x"),
	})
	if err != nil {
		t.Fatalf("Provision: %v", err)
	}
	if img["id"] == nil {
		t.Fatalf("baked image id must pass through as id: %v", img)
	}
}

func TestStatusMapping(t *testing.T) {
	cases := map[string]compute.VMState{
		"Creating":    compute.StateProvisioning,
		"Succeeded":   compute.StateRunning,
		"Deleting":    compute.StateTerminated,
		"Deallocated": compute.StateTerminated,
		"Failed":      compute.StateError,
	}
	for state, want := range cases {
		c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(fmt.Sprintf(`{"properties":{"provisioningState":%q}}`, state)))
		})
		got, err := c.Status(context.Background(), compute.VMRef{ProviderID: "solti-s-1"})
		if err != nil {
			t.Fatalf("Status(%s): %v", state, err)
		}
		if got != want {
			t.Fatalf("Status(%s) = %s, want %s", state, got, want)
		}
	}
}

func TestStatusMissingVM(t *testing.T) {
	c, _ := testCompute(t, func(_ *Compute, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":"NotFound","message":"gone"}}`))
	})
	if _, err := c.Status(context.Background(), compute.VMRef{ProviderID: "gone"}); err != nil {
		if !strings.Contains(err.Error(), "vm not found") {
			t.Fatalf("err = %v", err)
		}
	}
}

func TestTeardownDeletesVMAndNICIdempotently(t *testing.T) {
	deleted := map[string]bool{}
	c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "Microsoft.Compute/virtualMachines/solti-s-1"):
			deleted["vm"] = true
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+"/async/1")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "networkInterfaces/solti-s-1-nic"):
			if !deleted["vm"] {
				t.Error("NIC deleted before the VM")
			}
			deleted["nic"] = true
			w.Header().Set("Azure-AsyncOperation", c.endpoint()+"/async/1")
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/async/1"):
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "Succeeded"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	if err := c.Teardown(context.Background(), compute.VMRef{ProviderID: "solti-s-1"}); err != nil {
		t.Fatalf("Teardown: %v", err)
	}
	if !deleted["vm"] || !deleted["nic"] {
		t.Fatalf("deleted = %v", deleted)
	}
	// Idempotent: everything 404 → nil.
	c2, _ := testCompute(t, func(_ *Compute, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":{"code":"NotFound"}}`))
	})
	if err := c2.Teardown(context.Background(), compute.VMRef{ProviderID: "solti-s-1"}); err != nil {
		t.Fatalf("Teardown (already gone): %v", err)
	}
}

func TestListOrphansFilterAndClientRefilter(t *testing.T) {
	c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
		// The RP-scoped VM list must carry NO $filter (ARM 400s on it —
		// live-proven); the client re-filters instead.
		if r.Method != http.MethodGet || r.URL.Query().Get("$filter") != "" {
			t.Errorf("VM list must not carry $filter (ARM rejects it): %s %s", r.Method, r.URL.RawQuery)
		}
		w.Write([]byte(`{"value":[` +
			`{"name":"solti-orphan","location":"eastus","tags":{"solti_managed":"true","solti_session":"sess-orphan"},"properties":{"vmId":"id-1"}},` +
			`{"name":"solti-foreign","location":"eastus","tags":{"solti_managed":"true","solti_session":"other"}}]}`))
	})
	refs, err := c.ListOrphans(context.Background(), map[string]string{"solti_session": "sess-orphan"})
	if err != nil {
		t.Fatalf("ListOrphans: %v", err)
	}
	if len(refs) != 1 || refs[0].ProviderID != "solti-orphan" {
		t.Fatalf("refs = %+v (foreign sessions must be re-filtered out)", refs)
	}
}

func TestListZonesFromMappings(t *testing.T) {
	c, _ := testCompute(t, func(c *Compute, w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/locations/eastus") {
			t.Fatalf("path = %s", r.URL.Path)
		}
		w.Write([]byte(`{"name":"eastus","availabilityZoneMappings":[{"logicalZoneName":"1","physicalZoneName":"eastus-az1","zoneType":"Physical"},{"logicalZoneName":"2","physicalZoneName":"eastus-az2","zoneType":"Physical"}]}`))
	})
	zones, err := c.ListZones(context.Background(), "eastus")
	if err != nil {
		t.Fatalf("ListZones: %v", err)
	}
	if len(zones) != 2 || zones[0] != "1" {
		t.Fatalf("zones = %v", zones)
	}
}

func TestAzureStorageRoundTripAndSAS(t *testing.T) {
	clearSPEnv(t)
	spEnv(t)
	tp := NewTokenProvider()
	toks := newTokenServer(t)
	tp.aadHost = toks.aad.URL
	tp.now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	_ = toks

	var blobRequests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		blobRequests = append(blobRequests, r.Method+" "+r.URL.Path+"?"+r.URL.RawQuery)
		auth := r.Header.Get("Authorization")
		if auth != "Bearer aad-token-abc" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		switch {
		case r.Method == http.MethodPut && q.Get("restype") == "container":
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPost && q.Get("comp") == "userdelegationkey":
			w.Write([]byte(`<?xml version="1.0"?><UserDelegationKey><SignedOid>oid-1</SignedOid><SignedTid>tid-1</SignedTid><SignedStart>2026-12-23T11:55:05Z</SignedStart><SignedExpiry>2026-12-23T18:00:00Z</SignedExpiry><SignedService>b</SignedService><SignedVersion>2023-11-03</SignedVersion><Value>` +
				base64.StdEncoding.EncodeToString([]byte("delegation-key-bytes")) + `</Value></UserDelegationKey>`))
		case r.Method == http.MethodGet && q.Get("comp") == "list":
			w.Write([]byte(`<?xml version="1.0"?><EnumerationResults><Blobs><Blob><Name>solti-workspaces/p1/old</Name></Blob><Blob><Name>solti-workspaces/p1/deep/nested</Name></Blob></Blobs><NextMarker></NextMarker></EnumerationResults>`))
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	s, err := NewStorage(srv.URL, "solti-container", "solti-workspaces", tp)
	if err != nil {
		t.Fatalf("NewStorage: %v", err)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC) }
	s.HTTPClient = http.DefaultClient

	loc, err := s.EnsureWorkspace(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	if loc.Bucket != "solti-container" || loc.Prefix != "solti-workspaces/proj-1" {
		t.Fatalf("loc = %+v", loc)
	}
	if err := s.DeletePrefix(context.Background(), loc, "solti-workspaces/p1/"); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}

	putURL, err := s.PresignPut(context.Background(), loc, "cron-runs/r1/chat.jsonl", time.Hour)
	if err != nil {
		t.Fatalf("PresignPut: %v", err)
	}
	getURL, err := s.PresignGet(context.Background(), loc, "cron-runs/r1/chat.jsonl", time.Hour)
	if err != nil {
		t.Fatalf("PresignGet: %v", err)
	}

	// Verify the SAS signature by recomputing the documented
	// string-to-sign over the returned URL's parameters (pins the field
	// ORDER: sp, st, se, canonicalizedResource, "", "", spr, sv, sr,
	// "", "").
	for _, tc := range []struct{ name, sasURL, perms string }{
		{"put", putURL, "cw"},
		{"get", getURL, "r"},
	} {
		u, err := url.Parse(tc.sasURL)
		if err != nil {
			t.Fatalf("parse %s SAS: %v", tc.name, err)
		}
		if u.Scheme != "https" && !strings.HasPrefix(srv.URL, "http://") {
			t.Fatalf("%s SAS scheme = %s", tc.name, u.Scheme)
		}
		q := u.Query()
		// The SAS HMAC key is the DECODED delegation key (Azure spec).
		dkBytes, err := base64.StdEncoding.DecodeString(base64.StdEncoding.EncodeToString([]byte("delegation-key-bytes")))
		if err != nil {
			t.Fatalf("decode delegation key: %v", err)
		}
		mac := hmac.New(sha256.New, dkBytes)
		// Account name derives from the endpoint host label (the same
		// rule the provider applies; the httptest host label is the
		// account).
		account := strings.Split(u.Host, ".")[0]
		stringToSign := strings.Join([]string{
			tc.perms,    // sp
			q.Get("st"), // signedStart
			q.Get("se"), // signedExpiry
			"/blob/" + account + "/solti-container/cron-runs/r1/chat.jsonl", // canonicalizedResource
			"",           // signedIdentifier
			"",           // signedIP
			q.Get("spr"), // signedProtocol
			q.Get("sv"),  // signedVersion
			q.Get("sr"),  // signedResource
			"",           // signedTimestamp
			"",           // signedEncryptionScope
		}, "\n")
		mac.Write([]byte(stringToSign))
		want := base64.StdEncoding.EncodeToString(mac.Sum(nil))
		if q.Get("sig") != want {
			t.Fatalf("%s SAS signature mismatch: got %q want %q\nstring-to-sign:\n%s", tc.name, q.Get("sig"), want, stringToSign)
		}
		if q.Get("skoid") != "oid-1" || q.Get("sktid") != "tid-1" || q.Get("sks") != "b" {
			t.Fatalf("%s SAS delegation params missing: %v", tc.name, q)
		}
	}

	if len(blobRequests) < 4 {
		t.Fatalf("blob requests = %v", blobRequests)
	}
}

// toStringMap converts a decoded JSON tags object.
func toStringMap(v any) map[string]string {
	m, _ := v.(map[string]any)
	out := map[string]string{}
	for k, val := range m {
		s, _ := val.(string)
		out[k] = s
	}
	return out
}

func TestComputerNameSanitized(t *testing.T) {
	if got := computerName("solti-s-6c1f2e3a-4b5d-9e8f"); got != "soltis6c1f2e3a4" {
		t.Fatalf("computerName = %q", got)
	}
	if got := computerName("---"); got != "solti" {
		t.Fatalf("computerName degenerate = %q", got)
	}
}
