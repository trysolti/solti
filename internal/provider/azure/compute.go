// Azure Virtual Machines ComputeProvider (solti-oss spec §3.2) over the
// ARM REST API.
//
// Provisioning hygiene mirrors the GCP/AWS providers: Spot priority
// with Delete eviction, boot disk deleteOption=Delete, managed tags
// (solti_managed / solti_session + cron linkage), NO password auth and
// NO managed identity on the VM (workers receive no cloud identity),
// and no inbound NSG rule is ever created — the §7.2 traffic is
// outbound-only through the deployment's own subnet (the
// operator-provided deployment.vm.subnet_id; additive §3.1 key,
// documented in config).
//
// SSH: ARM rejects any Linux osProfile that carries neither an SSH
// key nor a password (live-proven: InvalidParameter "Authentication
// using either SSH or by user name and password must be enabled"), and
// osProfile (customData) itself is mandatory. So each Provision embeds
// a THROWAWAY per-session PUBLIC key generated in memory — the private
// side is discarded before Provision returns and is never stored or
// sent anywhere. Port 22 has no inbound route regardless: no public IP
// is attached and no NSG/allow rule is ever created, so the key is
// unusable even if a key were leaked.
//
// Each session gets its own NIC in that subnet (created at provision,
// deleted at teardown). The VM is created with the §7.2 cloud-init
// payload as customData (base64).
package azure

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// ManagedLabels are applied to every provisioned VM (the orphan
// reaper's input, §8).
const (
	LabelManaged = "solti_managed"
	LabelSession = "solti_session"
)

// stockImageURN is the zero-bake Ubuntu 24.04 LTS image (§7.4) — the
// Canonical server image, latest version (urn =
// publisher:offer:sku:version).
const stockImageURN = "Canonical:ubuntu-24_04-lts:server:latest"

// Compute is the Azure ComputeProvider.
type Compute struct {
	// SubscriptionID + ResourceGroup scope all ARM calls (the resource
	// group must pre-exist; the provider never creates or deletes it).
	SubscriptionID string
	ResourceGroup  string
	// Region is the ARM location (e.g. eastus).
	Region string
	// SubnetID is the deployment's subnet (deployment.vm.subnet_id):
	// per-session NICs attach here. Required — fail fast without it
	// (config.Validate enforces the same rule).
	SubnetID string
	// Tokens resolves the ambient AAD tokens.
	Tokens *TokenProvider
	// HTTPClient overrides the client (tests); nil = 60s default.
	HTTPClient *http.Client
	// PollLog, when set, receives one line per async-operation poll
	// (live e2e observability); nil in production (silent).
	PollLog io.Writer
	// armBase is the management endpoint (tests swap in httptest).
	armBase string
	// pollInterval spaces async-operation polls (tests shrink it).
	pollInterval time.Duration
	// now is the clock seam (tests).
	now func() time.Time
}

// NewCompute builds the provider against the real ARM endpoint with
// ambient tokens.
func NewCompute(subscriptionID, resourceGroup, region, subnetID string) (*Compute, error) {
	if subscriptionID == "" || resourceGroup == "" || region == "" || subnetID == "" {
		return nil, fmt.Errorf("azure: subscription, resource group, region and subnet are required (deployment.project_id / SOLTI_DEPLOYMENT_AZURE_RESOURCE_GROUP / deployment.region / deployment.vm.subnet_id)")
	}
	return &Compute{
		SubscriptionID: subscriptionID,
		ResourceGroup:  resourceGroup,
		Region:         region,
		SubnetID:       subnetID,
		Tokens:         NewTokenProvider(),
		pollInterval:   3 * time.Second,
		now:            time.Now,
	}, nil
}

// Name implements ComputeProvider.
func (c *Compute) Name() compute.ProviderName { return compute.Azure }

func (c *Compute) endpoint() string {
	if c.armBase != "" {
		return c.armBase
	}
	return defaultARMBase
}

// armReq performs a Bearer-authenticated ARM call, returning the status
// code and body. ARM async responses (202) carry the Azure-AsyncOperation
// header the caller polls.
func (c *Compute) armReq(ctx context.Context, method, path string, body any) (int, []byte, http.Header, error) {
	token, err := c.Tokens.ARMToken(ctx)
	if err != nil {
		return 0, nil, nil, err
	}
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, fmt.Errorf("azure: encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.endpoint()+path, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%w: %s %s: %v", compute.ErrProviderUnavailable, method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, nil, resp.Header, err
	}
	return resp.StatusCode, raw, resp.Header, nil
}

// armError converts a non-2xx response into the provider error
// vocabulary.
func armError(op string, status int, body []byte) error {
	if status == http.StatusNotFound {
		return fmt.Errorf("%w: %s (HTTP 404)", compute.ErrVMNotFound, op)
	}
	var doc struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	msg := ""
	if err := json.Unmarshal(body, &doc); err == nil && doc.Error != nil {
		msg = doc.Error.Code + ": " + doc.Error.Message
	} else {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 256 {
			msg = msg[:256]
		}
	}
	return fmt.Errorf("%w: %s (HTTP %d) %s", compute.ErrProviderUnavailable, op, status, msg)
}

// waitAsync polls an ARM async operation (202 responses) to completion.
func (c *Compute) waitAsync(ctx context.Context, header http.Header) error {
	target := header.Get("Azure-AsyncOperation")
	if target == "" {
		target = header.Get("Location")
	}
	if target == "" {
		return nil // synchronous completion
	}
	interval := c.pollInterval
	if interval <= 0 {
		interval = time.Second
	}
	emptyBodies := 0 // consecutive unusable poll bodies (reset on progress)
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return err
		}
		client := c.HTTPClient
		if client == nil {
			client = &http.Client{Timeout: 30 * time.Second}
		}
		// The operation-status endpoint sits on the management plane and
		// REQUIRES the same Bearer token (missing auth made every poll
		// return 401 with a status-less JSON body — an infinite loop, the
		// live-proven stall).
		if token, tokErr := c.Tokens.ARMToken(ctx); tokErr == nil {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("%w: poll async operation: %v", compute.ErrProviderUnavailable, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		// The operation-status endpoint is management-plane too: a 4xx/5xx
		// here is fatal, not "keep waiting" (an auth/URL problem would
		// otherwise loop forever — live-proven stall).
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("%w: poll async operation: HTTP %d: %.256s", compute.ErrProviderUnavailable, resp.StatusCode, string(raw))
		}
		var op struct {
			Status string `json:"status"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		parseErr := json.Unmarshal(raw, &op)
		switch op.Status {
		case "Succeeded":
			return nil
		case "InProgress", "":
			// Some async endpoints (Location style) answer with the
			// provisioning state inside a resource body.
			var res struct {
				Properties *struct {
					ProvisioningState string `json:"provisioningState"`
				} `json:"properties"`
			}
			if json.Unmarshal(raw, &res) == nil && res.Properties != nil {
				emptyBodies = 0 // resource-body polls still show progress
				switch res.Properties.ProvisioningState {
				case "Succeeded", "Deleting", "Deleted":
					return nil
				case "Failed", "Canceled":
					return fmt.Errorf("%w: async operation %s", compute.ErrProviderUnavailable, res.Properties.ProvisioningState)
				}
			}
			// Unusable body (empty / status-less JSON, e.g. 204 or {}):
			// tolerated briefly, then fatal — never an infinite loop.
			if parseErr != nil || (op.Status == "" && res.Properties == nil) {
				emptyBodies++
				if emptyBodies > 15 {
					return fmt.Errorf("%w: async operation returned %d unusable bodies (last: %.256s) — aborting instead of looping", compute.ErrProviderUnavailable, emptyBodies, string(raw))
				}
			}
		case "Failed", "Canceled":
			msg := op.Status
			if op.Error != nil && op.Error.Message != "" {
				msg = op.Error.Message
			}
			return fmt.Errorf("%w: async operation failed: %s", compute.ErrProviderUnavailable, msg)
		default:
			return fmt.Errorf("%w: async operation status %q", compute.ErrProviderUnavailable, op.Status)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: waiting for async operation: %v", compute.ErrProviderUnavailable, ctx.Err())
		case <-time.After(interval):
		}
		if c.PollLog != nil {
			fmt.Fprintf(c.PollLog, "	[poll] %s\n", op.Status)
		}
	}
}

// --- ARM resource shapes (only what Solti sends/reads) ---

type vmProperties struct {
	VMID              string `json:"vmId"`
	ProvisioningState string `json:"provisioningState"`
}

type vmResource struct {
	Name       string            `json:"name"`
	ID         string            `json:"id"`
	Location   string            `json:"location"`
	Tags       map[string]string `json:"tags"`
	Properties *vmProperties     `json:"properties,omitempty"`
}

// Provision implements ComputeProvider: NIC in the deployment subnet,
// then the Spot VM bound to it.
func (c *Compute) Provision(ctx context.Context, spec compute.VMSpec) (compute.VMRef, error) {
	if c.SubnetID == "" {
		return compute.VMRef{}, fmt.Errorf("azure: deployment.vm.subnet_id is required (per-session NICs attach to it)")
	}
	tags := map[string]string{LabelManaged: "true", LabelSession: spec.SessionID}
	for k, v := range spec.Labels {
		tags[k] = v
	}
	nicName := spec.Name + "-nic"
	// Throwaway per-session SSH public key (see package comment): the
	// private side is discarded immediately — only this string is ever
	// materialized.
	keyData, err := throwawaySSHPublicKey()
	if err != nil {
		return compute.VMRef{}, fmt.Errorf("azure: throwaway ssh key: %w", err)
	}
	nicBody := map[string]any{
		"location": c.Region,
		"tags":     tags,
		"properties": map[string]any{
			"ipConfigurations": []map[string]any{{
				"name": "ipconfig0",
				"properties": map[string]any{
					"subnet": map[string]string{"id": c.SubnetID},
					// No public IP: VMs are outbound-only (§7.2). A
					// NAT-equipped VNet provides egress; none is created.
					"privateIPAllocationMethod": "Dynamic",
				},
			}},
			// No NSG is attached or created — inbound is governed by the
			// VNet/subnet the operator provides (default-deny preserved).
		},
	}
	status, raw, header, err := c.armReq(ctx, http.MethodPut,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Network/networkInterfaces/"+nicName+"?api-version="+apiVersion, nicBody)
	if err != nil {
		return compute.VMRef{}, err
	}
	if status < 200 || status >= 300 {
		return compute.VMRef{}, armError("create NIC "+nicName, status, raw)
	}
	if err := c.waitAsync(ctx, header); err != nil {
		return compute.VMRef{}, err
	}

	vmBody := map[string]any{
		"location": c.Region,
		"tags":     tags,
		"properties": map[string]any{
			"hardwareProfile": map[string]string{"vmSize": spec.Size.Family},
			"storageProfile": map[string]any{
				"imageReference": imageReference(spec.ImageRef),
				"osDisk": map[string]any{
					"createOption": "FromImage",
					"deleteOption": "Delete",
					"diskSizeGB":   spec.DiskGB,
					"managedDisk":  map[string]string{"storageAccountType": "Standard_LRS"},
				},
			},
			"osProfile": map[string]any{
				"computerName":  computerName(spec.Name),
				"adminUsername": "solti",
				"linuxConfiguration": map[string]any{
					// No password auth. The throwaway public key below is
					// NOT a credential channel — ARM requires one auth
					// method per osProfile (proven live) and this is the
					// least-privileged form: the private key never exists
					// outside Provision's stack frame, and port 22 has no
					// inbound route (no public IP, no NSG allow rule).
					"disablePasswordAuthentication": true,
					"ssh": map[string]any{
						"publicKeys": []map[string]any{{
							"path":    "/home/solti/.ssh/authorized_keys",
							"keyData": keyData,
						}},
					},
				},
				"customData": base64.StdEncoding.EncodeToString(spec.UserData),
			},
			// Spot priority with Delete eviction (the session teardown
			// deletes the VM anyway).
			"priority":       "Spot",
			"evictionPolicy": "Delete",
			"networkProfile": map[string]any{
				"networkInterfaces": []map[string]any{{
					"id":         nicID(c.SubscriptionID, c.ResourceGroup, nicName),
					"properties": map[string]bool{"primary": true},
				}},
			},
		},
	}
	status, raw, header, err = c.armReq(ctx, http.MethodPut,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Compute/virtualMachines/"+spec.Name+"?api-version="+apiVersion, vmBody)
	if err != nil {
		return compute.VMRef{}, err
	}
	if status < 200 || status >= 300 {
		return compute.VMRef{}, armError("create VM "+spec.Name, status, raw)
	}
	if err := c.waitAsync(ctx, header); err != nil {
		return compute.VMRef{}, err
	}
	// Read the VM to capture vmId — the metadata-server identifier the
	// §7.2 binding compares against (Azure IMDS reports this GUID).
	var out vmResource
	status, raw, _, err = c.armReq(ctx, http.MethodGet,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Compute/virtualMachines/"+spec.Name+"?api-version="+apiVersion, nil)
	if err != nil {
		return compute.VMRef{}, err
	}
	if status >= 200 && status < 300 && json.Unmarshal(raw, &out) == nil && out.Properties != nil && out.Properties.VMID != "" {
		return compute.VMRef{
			Provider:   compute.Azure,
			ProviderID: spec.Name,
			MetadataID: out.Properties.VMID,
			Zone:       spec.Zone,
			Region:     c.Region,
		}, nil
	}
	return compute.VMRef{
		Provider:   compute.Azure,
		ProviderID: spec.Name,
		Zone:       spec.Zone,
		Region:     c.Region,
	}, nil
}

// imageReference parses a baked image id (/subscriptions/.../images/…)
// or a Canonical URN publisher:offer:sku:version (§7.4 stock).
func imageReference(ref string) map[string]any {
	if strings.HasPrefix(ref, "/subscriptions/") || strings.HasPrefix(ref, "/SharedGalleries/") || strings.HasPrefix(ref, "/Communities/") {
		return map[string]any{"id": ref}
	}
	parts := strings.Split(ref, ":")
	if len(parts) == 4 {
		return map[string]any{
			"publisher": parts[0],
			"offer":     parts[1],
			"sku":       parts[2],
			"version":   parts[3],
		}
	}
	// Unknown ref shape: pass through as URN-ish; ARM rejects invalid
	// shapes loudly (fail-fast provisioning).
	return map[string]any{"id": ref}
}

// throwawaySSHPublicKey returns a fresh ed25519 public key in OpenSSH
// single-line format. The private half is discarded inside this call
// (never returned, never stored) — ARM demands an auth method per Linux
// osProfile and a never-solvable public key is the least-privileged
// answer (see package comment).
func throwawaySSHPublicKey() (string, error) {
	pub, _, err := ed25519.GenerateKey(rand.Reader) // pub FIRST — the 64-byte second return is the PRIVATE key
	if err != nil {
		return "", err
	}
	sshString := func(s string) []byte {
		out := make([]byte, 4, 4+len(s))
		binary.BigEndian.PutUint32(out, uint32(len(s)))
		return append(out, s...)
	}
	blob := sshString("ssh-ed25519")
	blob = append(blob, sshString(string(pub))...)
	return "ssh-ed25519 " + base64.StdEncoding.EncodeToString(blob) + " solti-throwaway", nil
}

// computerName sanitizes an Azure computer name (≤15 chars, no dashes).
func computerName(name string) string {
	sanitized := strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			return r
		}
		if r >= 'A' && r <= 'Z' {
			return r // ARM folds case; keep alphanumerics only below
		}
		return -1
	}, name)
	if sanitized == "" {
		sanitized = "solti"
	}
	if len(sanitized) > 15 {
		sanitized = sanitized[:15]
	}
	return strings.ToLower(sanitized)
}

func nicID(sub, rg, name string) string {
	return "/subscriptions/" + sub + "/resourceGroups/" + rg + "/providers/Microsoft.Network/networkInterfaces/" + name
}

// Status implements ComputeProvider.
func (c *Compute) Status(ctx context.Context, ref compute.VMRef) (compute.VMState, error) {
	status, raw, _, err := c.armReq(ctx, http.MethodGet,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Compute/virtualMachines/"+ref.ProviderID+"?api-version="+apiVersion, nil)
	if err != nil {
		return "", err
	}
	if status == http.StatusNotFound {
		return compute.StateTerminated, compute.ErrVMNotFound
	}
	if status < 200 || status >= 300 {
		return "", armError("get VM "+ref.ProviderID, status, raw)
	}
	var out vmResource
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("%w: decode VM: %v", compute.ErrProviderUnavailable, err)
	}
	state := ""
	if out.Properties != nil {
		state = out.Properties.ProvisioningState
	}
	switch state {
	case "Creating", "Pending", "Updating":
		return compute.StateProvisioning, nil
	case "Succeeded":
		return compute.StateRunning, nil
	case "Deleting", "Deleted", "Deallocating", "Deallocated", "Canceled":
		return compute.StateTerminated, nil
	case "Failed":
		return compute.StateError, nil
	default:
		return "", fmt.Errorf("%w: unknown VM provisioningState %q", compute.ErrProviderUnavailable, state)
	}
}

// Teardown implements ComputeProvider (idempotent): delete the VM, then
// the per-session NIC. Missing resources succeed.
func (c *Compute) Teardown(ctx context.Context, ref compute.VMRef) error {
	status, raw, header, err := c.armReq(ctx, http.MethodDelete,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Compute/virtualMachines/"+ref.ProviderID+"?api-version="+apiVersion, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		// VM already gone; the NIC may still exist — clean it up.
	} else if status < 200 || status >= 300 {
		return armError("delete VM "+ref.ProviderID, status, raw)
	} else if err := c.waitAsync(ctx, header); err != nil {
		return err
	}
	nicName := ref.ProviderID + "-nic"
	status, raw, header, err = c.armReq(ctx, http.MethodDelete,
		"/subscriptions/"+c.SubscriptionID+"/resourceGroups/"+c.ResourceGroup+"/providers/Microsoft.Network/networkInterfaces/"+nicName+"?api-version="+apiVersion, nil)
	if err != nil {
		return err
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return armError("delete NIC "+nicName, status, raw)
	}
	return c.waitAsync(ctx, header)
}

// orphanVM is the list-response item (tags present; provisioningState
// optional).
type orphanVM struct {
	Name       string            `json:"name"`
	Location   string            `json:"location"`
	Tags       map[string]string `json:"tags"`
	Properties *vmProperties     `json:"properties"`
}

// ListOrphans implements ComputeProvider: managed VMs carrying ALL the
// given tags — the reaper sweep input (§8). The RP-scoped
// resource-group VM list REJECTS $filter (live-proven: HTTP 400 "The
// request URL is not valid" — tag filtering is only available on the
// subscription-wide /resources list), so the whole RG is listed and
// re-filtered client-side (the RG is deployment-scoped anyway),
// following nextLink pagination.
func (c *Compute) ListOrphans(ctx context.Context, labels map[string]string) ([]compute.VMRef, error) {
	full := map[string]string{LabelManaged: "true"}
	for k, v := range labels {
		full[k] = v
	}
	var refs []compute.VMRef
	path := "/subscriptions/" + c.SubscriptionID + "/resourceGroups/" + c.ResourceGroup +
		"/providers/Microsoft.Compute/virtualMachines?api-version=" + apiVersion
	for {
		status, raw, _, err := c.armReq(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, err
		}
		if status < 200 || status >= 300 {
			return nil, armError("list VMs", status, raw)
		}
		var page struct {
			Value    []orphanVM `json:"value"`
			NextLink string     `json:"nextLink"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			return nil, fmt.Errorf("%w: decode VM list: %v", compute.ErrProviderUnavailable, err)
		}
		for _, vm := range page.Value {
			if !vmHasAllTags(vm, full) {
				continue
			}
			refs = append(refs, compute.VMRef{
				Provider:   compute.Azure,
				ProviderID: vm.Name,
				Region:     vm.Location,
			})
		}
		if page.NextLink == "" {
			break
		}
		path = strings.TrimPrefix(page.NextLink, c.endpoint())
	}
	return refs, nil
}

// vmHasAllTags re-filters client-side (the API filter only carried the
// managed tag pair).
func vmHasAllTags(vm orphanVM, want map[string]string) bool {
	for k, v := range want {
		if vm.Tags[k] != v {
			return false
		}
	}
	return true
}

// ListZones implements the router.ZoneLister capability (§3.5): the
// region's logical availability zones from the location's
// availabilityZoneMappings.
func (c *Compute) ListZones(ctx context.Context, region string) ([]string, error) {
	status, raw, _, err := c.armReq(ctx, http.MethodGet,
		"/subscriptions/"+c.SubscriptionID+"/locations/"+url.PathEscape(region)+"?api-version="+locationsAPIVersion, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, armError("list zones "+region, status, raw)
	}
	var loc struct {
		AvailabilityZoneMappings []struct {
			LogicalZoneName string `json:"logicalZoneName"`
			ZoneType        string `json:"zoneType"`
		} `json:"availabilityZoneMappings"`
	}
	if err := json.Unmarshal(raw, &loc); err != nil {
		return nil, fmt.Errorf("%w: decode location: %v", compute.ErrProviderUnavailable, err)
	}
	var zones []string
	for _, m := range loc.AvailabilityZoneMappings {
		if m.LogicalZoneName != "" {
			zones = append(zones, m.LogicalZoneName)
		}
	}
	return zones, nil
}
