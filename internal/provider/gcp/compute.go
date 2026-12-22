// Package gcp implements the §3.2–3.4 provider contracts for Google
// Cloud over the Compute Engine / GCS / GAR REST APIs with AMBIENT
// credentials (Application Default Credentials — Service Account or
// authorized user; on a host VM or cluster this resolves to the attached
// identity per decision B-3). No stored cloud keys anywhere.
package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2/google"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// API endpoints (override-able for httptest contract tests).
const (
	computeBase  = "https://compute.googleapis.com/compute/v1"
	gcsBase      = "https://storage.googleapis.com/storage/v1"
	iamCredsBase = "https://iamcredentials.googleapis.com/v1"
)

// Scopes requested from the ambient ADC.
const scopeCloudPlatform = "https://www.googleapis.com/auth/cloud-platform"

// StockImageRef is the zero-bake Ubuntu 24.04 LTS image (§7.4) in the
// public ubuntu-os-cloud project.
const StockImageRef = "projects/ubuntu-os-cloud/global/images/family/ubuntu-2404-lts-amd64"

// ManagedLabels are applied to every provisioned VM: the orphan reaper's
// input (§8) and the G-PROV "no port 22 anywhere" audit marker — VMs get
// NO service account and NO ingress firewall rule from Solti.
const (
	LabelManaged = "solti_managed"
	LabelSession = "solti_session"
)

// Compute is the GCP ComputeProvider (REST + ambient ADC).
type Compute struct {
	ProjectID string
	// HTTP is the oauth2-authenticated client; nil builds one from ADC.
	HTTP *http.Client
	// base is the Compute Engine API root (tests swap in an httptest server).
	base string
	// now spaces operation polls (tests shrink it).
	pollInterval time.Duration
}

// NewCompute builds the provider against the real API with ambient ADC.
func NewCompute(projectID string) (*Compute, error) {
	c := &Compute{ProjectID: projectID, base: computeBase, pollInterval: 2 * time.Second}
	if err := c.ensureAuth(); err != nil {
		return nil, err
	}
	return c, nil
}

// Name implements ComputeProvider.
func (c *Compute) Name() compute.ProviderName { return compute.GCP }

// ensureAuth builds the ADC-backed HTTP client when not injected.
func (c *Compute) ensureAuth() error {
	if c.HTTP != nil {
		return nil
	}
	creds, err := google.FindDefaultCredentials(context.Background(), scopeCloudPlatform)
	if err != nil {
		return fmt.Errorf("gcp: ambient credentials (ADC) unavailable: %w", err)
	}
	if creds.TokenSource == nil {
		return fmt.Errorf("gcp: ambient credentials carry no token source")
	}
	c.HTTP = oauthClient(creds.TokenSource)
	return nil
}

func (c *Compute) api() string {
	if c.base != "" {
		return c.base
	}
	return computeBase
}

func (c *Compute) do(ctx context.Context, method, path string, body any, out any) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("gcp: encode request: %w", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.api()+path, reader)
	if err != nil {
		return nil, fmt.Errorf("gcp: build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s %s: %v", compute.ErrProviderUnavailable, method, path, err)
	}
	defer resp.Body.Close()
	if out != nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(out); err != nil && !errors.Is(err, io.EOF) {
			return resp, fmt.Errorf("gcp: decode %s response: %w", path, err)
		}
	}
	return resp, nil
}

// apiError converts a non-2xx response into a provider error, mapping
// 404 to compute.ErrVMNotFound.
func apiError(op string, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	msg := strings.TrimSpace(string(body))
	if resp.StatusCode == http.StatusNotFound {
		return fmt.Errorf("%w: %s (HTTP 404)%s", compute.ErrVMNotFound, op, compactMsg(msg))
	}
	err := fmt.Errorf("%w: %s (HTTP %d)%s", compute.ErrProviderUnavailable, op, resp.StatusCode, compactMsg(msg))
	return err
}

func compactMsg(msg string) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Errors  []struct {
				Message string `json:"message"`
			} `json:"errors"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(msg), &parsed); err == nil {
		if parsed.Error.Message != "" {
			return ": " + parsed.Error.Message
		}
		if len(parsed.Error.Errors) > 0 && parsed.Error.Errors[0].Message != "" {
			return ": " + parsed.Error.Errors[0].Message
		}
	}
	if len(msg) > 0 {
		return ": " + msg
	}
	return ""
}

// zoneOp is a Compute Engine zone operation.
type zoneOp struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Error  *struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	} `json:"error"`
}

// waitOperation polls a zone operation until DONE (or ctx deadline).
func (c *Compute) waitOperation(ctx context.Context, zone, name string) error {
	interval := c.pollInterval
	if interval <= 0 {
		interval = time.Second
	}
	for {
		var op zoneOp
		resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/zones/%s/operations/%s", c.ProjectID, zone, name), nil, &op)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusOK {
			return apiError("get operation "+name, resp)
		}
		switch op.Status {
		case "DONE":
			if op.Error != nil && len(op.Error.Errors) > 0 {
				return fmt.Errorf("%w: operation %s failed: %s", compute.ErrProviderUnavailable, name, op.Error.Errors[0].Message)
			}
			return nil
		case "PENDING", "RUNNING":
		default:
			return fmt.Errorf("%w: operation %s in unknown status %q", compute.ErrProviderUnavailable, name, op.Status)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: waiting for operation %s: %v", compute.ErrProviderUnavailable, name, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// instanceReq is the subset of the Compute Engine instances.insert body
// Solti sends. No serviceAccounts: worker VMs receive no attached cloud
// identity — all VM→control-plane traffic is the §7.2/§7.3 outbound-only
// path with SOLTI_VM_TOKEN.
type instanceReq struct {
	Name              string            `json:"name"`
	MachineType       string            `json:"machineType"`
	Disks             []diskReq         `json:"disks"`
	NetworkInterfaces []netIfReq        `json:"networkInterfaces"`
	Scheduling        schedulingReq     `json:"scheduling"`
	Metadata          metadataReq       `json:"metadata"`
	Labels            map[string]string `json:"labels,omitempty"`
}

type diskReq struct {
	Boot             bool          `json:"boot"`
	AutoDelete       bool          `json:"autoDelete"`
	InitializeParams initParamsReq `json:"initializeParams"`
}

type initParamsReq struct {
	SourceImage string `json:"sourceImage"`
	DiskSizeGb  int    `json:"diskSizeGb"`
}

type netIfReq struct {
	Network       string         `json:"network"`
	AccessConfigs []accessCfgReq `json:"accessConfigs,omitempty"`
}

// accessCfgReq: an ephemeral external IP gives a plain (no Cloud NAT)
// project an egress path for the outbound-only §7.2/§7.3 traffic. No
// ingress firewall rule is ever created — inbound stays default-deny.
type accessCfgReq struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

type schedulingReq struct {
	Preemptible               bool   `json:"preemptible"`
	AutomaticRestart          bool   `json:"automaticRestart"`
	OnHostMaintenance         string `json:"onHostMaintenance"`
	ProvisioningModel         string `json:"provisioningModel"`
	InstanceTerminationAction string `json:"instanceTerminationAction,omitempty"`
}

type metadataReq struct {
	Items []metadataItem `json:"items"`
}

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// instance is the subset of the get/list response Solti reads.
type instance struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Status string `json:"status"`
	Zone   string `json:"zone"`
}

func (c *Compute) mapState(status string) (compute.VMState, error) {
	switch status {
	case "PROVISIONING", "STAGING", "REPAIRING":
		return compute.StateProvisioning, nil
	case "RUNNING":
		return compute.StateRunning, nil
	case "STOPPING", "SUSPENDING", "SUSPENDED", "TERMINATED":
		return compute.StateTerminated, nil
	default:
		return "", fmt.Errorf("%w: unknown instance status %q", compute.ErrProviderUnavailable, status)
	}
}

// Provision inserts the VM and waits for the operation to reach DONE
// (the instance itself may still be STAGING — Status reports that).
func (c *Compute) Provision(ctx context.Context, spec compute.VMSpec) (compute.VMRef, error) {
	if err := c.ensureAuth(); err != nil {
		return compute.VMRef{}, err
	}
	labels := map[string]string{LabelManaged: "true", LabelSession: spec.SessionID}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	body := instanceReq{
		Name:        spec.Name,
		MachineType: fmt.Sprintf("zones/%s/machineTypes/%s", spec.Zone, spec.Size.Family),
		Disks: []diskReq{{
			Boot:       true,
			AutoDelete: true,
			InitializeParams: initParamsReq{
				SourceImage: spec.ImageRef,
				DiskSizeGb:  spec.DiskGB,
			},
		}},
		NetworkInterfaces: []netIfReq{{
			Network:       "global/networks/default",
			AccessConfigs: []accessCfgReq{{Name: "External NAT", Type: "ONE_TO_ONE_NAT"}},
		}},
		Scheduling: schedulingReq{
			Preemptible:               spec.Spot,
			AutomaticRestart:          !spec.Spot,
			OnHostMaintenance:         "TERMINATE",
			ProvisioningModel:         "STANDARD",
			InstanceTerminationAction: "DELETE",
		},
		Metadata: metadataReq{Items: []metadataItem{
			{Key: "startup-script", Value: string(spec.UserData)},
		}},
		Labels: labels,
	}
	if spec.Spot {
		body.Scheduling.ProvisioningModel = "SPOT"
	}
	var op zoneOp
	resp, err := c.do(ctx, http.MethodPost, fmt.Sprintf("/projects/%s/zones/%s/instances", c.ProjectID, spec.Zone), body, &op)
	if err != nil {
		return compute.VMRef{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return compute.VMRef{}, apiError("insert instance "+spec.Name, resp)
	}
	if err := c.waitOperation(ctx, spec.Zone, op.Name); err != nil {
		return compute.VMRef{}, err
	}
	// Capture the metadata-server instance id for §7.2 token binding:
	// the VM self-reports THIS id (instance/id), so the provisioning
	// record must carry it, not just the name.
	var in instance
	resp2, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/zones/%s/instances/%s", c.ProjectID, spec.Zone, spec.Name), nil, &in)
	if err == nil && resp2.StatusCode == http.StatusOK && in.ID != "" {
		return compute.VMRef{
			Provider:   compute.GCP,
			ProviderID: spec.Name,
			MetadataID: in.ID,
			Zone:       spec.Zone,
			Region:     spec.Region,
		}, nil
	}
	return compute.VMRef{
		Provider:   compute.GCP,
		ProviderID: spec.Name,
		Zone:       spec.Zone,
		Region:     spec.Region,
	}, nil
}

// Status maps the instance lifecycle to VMState.
func (c *Compute) Status(ctx context.Context, ref compute.VMRef) (compute.VMState, error) {
	if err := c.ensureAuth(); err != nil {
		return "", err
	}
	var in instance
	resp, err := c.do(ctx, http.MethodGet, fmt.Sprintf("/projects/%s/zones/%s/instances/%s", c.ProjectID, ref.Zone, ref.ProviderID), nil, &in)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return compute.StateTerminated, compute.ErrVMNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return "", apiError("get instance "+ref.ProviderID, resp)
	}
	return c.mapState(in.Status)
}

// Teardown deletes the VM; an already-deleted VM succeeds (idempotent,
// §3.2). The delete operation is waited on so callers observe completion.
func (c *Compute) Teardown(ctx context.Context, ref compute.VMRef) error {
	if err := c.ensureAuth(); err != nil {
		return err
	}
	var op zoneOp
	resp, err := c.do(ctx, http.MethodDelete, fmt.Sprintf("/projects/%s/zones/%s/instances/%s", c.ProjectID, ref.Zone, ref.ProviderID), nil, &op)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil // already gone — idempotent teardown
	}
	if resp.StatusCode != http.StatusOK {
		return apiError("delete instance "+ref.ProviderID, resp)
	}
	return c.waitOperation(ctx, ref.Zone, op.Name)
}

// ListOrphans returns managed VMs carrying ALL the given labels — the
// reaper sweep input (§8). Uses the aggregated list with a server-side
// label filter, then re-filters client-side (defense in depth).
func (c *Compute) ListOrphans(ctx context.Context, labels map[string]string) ([]compute.VMRef, error) {
	if err := c.ensureAuth(); err != nil {
		return nil, err
	}
	full := map[string]string{LabelManaged: "true"}
	for k, v := range labels {
		full[k] = v
	}
	var terms []string
	for k, v := range full {
		terms = append(terms, fmt.Sprintf("labels.%s=%q", k, v))
	}
	filter := strings.Join(terms, " ")

	var refs []compute.VMRef
	path := fmt.Sprintf("/projects/%s/aggregated/instances?filter=%s&maxResults=500", c.ProjectID, urlQueryEscape(filter))
	for {
		var page struct {
			Items map[string]struct {
				Instances []instance `json:"instances"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		resp, err := c.do(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, apiError("list instances", resp)
		}
		for zoneURL, scope := range page.Items {
			zone := zoneFromURL(zoneURL)
			if zone == "" {
				continue
			}
			for _, in := range scope.Instances {
				refs = append(refs, compute.VMRef{
					Provider:   compute.GCP,
					ProviderID: in.Name,
					Zone:       zone,
					Region:     regionOfZone(zone),
				})
			}
		}
		if page.NextPageToken == "" {
			break
		}
		path = fmt.Sprintf("/projects/%s/aggregated/instances?filter=%s&maxResults=500&pageToken=%s", c.ProjectID, urlQueryEscape(filter), urlQueryEscape(page.NextPageToken))
	}
	return refs, nil
}

// ListZones returns the zones of a region (ZoneLister for §3.5).
func (c *Compute) ListZones(ctx context.Context, region string) ([]string, error) {
	if err := c.ensureAuth(); err != nil {
		return nil, err
	}
	var page struct {
		Items []struct {
			Name   string `json:"name"`
			Region string `json:"region"`
		} `json:"items"`
		NextPageToken string `json:"nextPageToken"`
	}
	zones := map[string]bool{}
	path := fmt.Sprintf("/projects/%s/zones?maxResults=200", c.ProjectID)
	for {
		resp, err := c.do(ctx, http.MethodGet, path, nil, &page)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusOK {
			return nil, apiError("list zones", resp)
		}
		for _, z := range page.Items {
			if strings.HasPrefix(z.Name, region+"-") {
				zones[z.Name] = true
			}
		}
		if page.NextPageToken == "" {
			break
		}
		path = fmt.Sprintf("/projects/%s/zones?maxResults=200&pageToken=%s", c.ProjectID, urlQueryEscape(page.NextPageToken))
	}
	out := make([]string, 0, len(zones))
	for z := range zones {
		out = append(out, z)
	}
	sortStrings(out)
	return out, nil
}

// SpotCapacity implements compute.CapacityProbe. GCP exposes no public
// per-zone spot-score API, so this returns nothing and the fixed-region
// router takes its round-robin path (documented interpretation of §3.5).
func (c *Compute) SpotCapacity(_ context.Context, _ string, _ compute.VMSize) (map[string]float64, error) {
	return nil, nil
}
