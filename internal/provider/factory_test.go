package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/config"
	"github.com/solti-oss/solti/internal/provider/compute"
	"github.com/solti-oss/solti/internal/provider/storage"
)

func awsConfig(region string) *config.Config {
	return &config.Config{
		Server:     config.ServerConfig{DB: "postgres://x"},
		Deployment: config.DeploymentConfig{Cloud: "aws", Region: region, ProjectID: "340104772384"},
	}
}

func azureConfig() *config.Config {
	return &config.Config{
		Server:     config.ServerConfig{DB: "postgres://x"},
		Deployment: config.DeploymentConfig{Cloud: "azure", Region: "eastus", ProjectID: "11111111-2222-3333-4444-555555555555", VM: config.VMConfig{SubnetID: "/subscriptions/sub/resourceGroups/rg/providers/Microsoft.Network/virtualNetworks/vnet/subnets/s", AzureResourceGroup: "rg-solti"}},
	}
}

func TestComputeFactoryAWS(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "factory-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "factory-secret")
	prov, err := Compute(awsConfig("us-east-1"))
	if err != nil {
		t.Fatalf("Compute(aws): %v", err)
	}
	if prov.Name() != compute.AWS {
		t.Fatalf("name = %v", prov.Name())
	}
	// The provider must implement the router ZoneLister capability (§3.5).
	if _, ok := prov.(interface {
		ListZones(ctx context.Context, region string) ([]string, error)
	}); !ok {
		t.Fatal("aws provider lacks the ZoneLister capability")
	}
}

func TestComputeFactoryAzure(t *testing.T) {
	prov, err := Compute(azureConfig())
	if err != nil {
		t.Fatalf("Compute(azure): %v", err)
	}
	if prov.Name() != compute.Azure {
		t.Fatalf("name = %v", prov.Name())
	}
}

func TestComputeFactoryAzureRequiresSubnet(t *testing.T) {
	cfg := azureConfig()
	cfg.Deployment.VM.SubnetID = ""
	if _, err := Compute(cfg); err == nil {
		t.Fatal("azure without deployment.vm.subnet_id must fail boot")
	}
	cfg2 := azureConfig()
	cfg2.Deployment.VM.AzureResourceGroup = ""
	if _, err := Compute(cfg2); err == nil {
		t.Fatal("azure without deployment.vm.azure_resource_group must fail boot")
	}
}

func TestStorageFactoryS3(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "factory-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "factory-secret")
	t.Setenv("AWS_SESSION_TOKEN", "factory-token")
	cfg := awsConfig("us-east-1")
	cfg.Storage = config.StorageConfig{Provider: "s3", Bucket: "solti-bucket", Prefix: "solti-workspaces"}
	st, err := Storage(cfg, StorageDeps{})
	if err != nil {
		t.Fatalf("Storage(s3): %v", err)
	}
	if st.Name() != "s3compat" {
		t.Fatalf("name = %q", st.Name())
	}
	// Offline proof of the virtual-host + session-token presign path:
	// the bucket moves into the host and the ambient role token signs
	// as a query parameter (network-free).
	put, err := st.PresignPut(context.Background(), storage.Location{Bucket: "solti-bucket", Prefix: "solti-workspaces/proj-1"}, "cron-runs/r1/chat.jsonl", time.Hour)
	if err != nil {
		t.Fatalf("PresignPut: %v", err)
	}
	u, err := url.Parse(put)
	if err != nil {
		t.Fatalf("parse presigned url: %v", err)
	}
	if !strings.HasPrefix(u.Host, "solti-bucket.s3.us-east-1.amazonaws.com") {
		t.Fatalf("virtual-host addressing missing: %q", u.Host)
	}
	if u.Query().Get("X-Amz-Security-Token") != "factory-token" {
		t.Fatalf("ambient session token missing from presign: %v", u.Query())
	}
	if !strings.Contains(put, "cron-runs/r1/chat.jsonl") {
		t.Fatalf("key missing from presigned url: %q", put)
	}
}

func TestStorageFactoryS3RequiresAmbientCreds(t *testing.T) {
	os.Unsetenv("AWS_ACCESS_KEY_ID")
	os.Unsetenv("AWS_SECRET_ACCESS_KEY")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "absent"))
	cfg := awsConfig("us-east-1")
	cfg.Storage = config.StorageConfig{Provider: "s3", Bucket: "b"}
	if _, err := Storage(cfg, StorageDeps{}); err == nil {
		t.Fatal("s3 storage without ambient credentials must fail boot")
	}
}

func TestStorageFactoryAZBlob(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cfg := azureConfig()
	cfg.Storage = config.StorageConfig{Provider: "azblob", Bucket: "solti-container", Endpoint: srv.URL}
	st, err := Storage(cfg, StorageDeps{})
	if err != nil {
		t.Fatalf("Storage(azblob): %v", err)
	}
	if st.Name() != "azblob" {
		t.Fatalf("name = %q", st.Name())
	}
}

func TestBakerFactoryAWSAndAzure(t *testing.T) {
	baker, err := Baker(awsConfig("us-east-1"))
	if err != nil {
		t.Fatalf("Baker(aws): %v", err)
	}
	if baker == nil {
		t.Fatal("nil aws baker")
	}
	baker2, err := Baker(azureConfig())
	if err != nil {
		t.Fatalf("Baker(azure): %v", err)
	}
	// The azure stock image is a region-independent URN (no network).
	urn, err := baker2.StockImage(context.Background(), "eastus")
	if err != nil {
		t.Fatalf("azure StockImage: %v", err)
	}
	if urn == "" {
		t.Fatal("empty stock urn")
	}
}
