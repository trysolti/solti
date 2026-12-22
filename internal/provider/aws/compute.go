// EC2 ComputeProvider (solti-oss spec §3.2) over the EC2 Query API
// (Action=…&Version=…, SigV4-signed form POST, XML responses).
//
// Provisioning hygiene mirrors the GCP provider: SPOT model with
// terminate-on-interruption, NO key pairs (port 22 never exists), NO
// instance profile (workers receive no cloud identity), boot disk
// delete-on-termination, managed tags (solti_managed / solti_session +
// cron linkage), and no security-group ingress rule ever created (the
// VPC default SG stays default-deny inbound / open egress — the §7.2
// traffic is outbound-only). The instance id (i-…) doubles as the
// metadata-server id for the §7.2 token binding (AWS has one
// identifier space).
package aws

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

// API defaults (overridable for httptest contract tests).
const (
	defaultEC2Host = "ec2.%s.amazonaws.com"
	defaultSSMHost = "ssm.%s.amazonaws.com"
	ec2Version     = "2016-11-15"
	ssmVersion     = "2014-11-06"
	// stockAMISSMParam is the canonical public SSM parameter for the
	// Ubuntu 24.04 LTS amd64 EBS AMI (§7.4 zero-bake fallback; maintained
	// by Canonical under /aws/service/canonical/...).
	stockAMISSMParam = "/aws/service/canonical/ubuntu/server/24.04/stable/current/amd64/hvm/ebs-gp3/ami-id"
)

// ManagedLabels are applied to every provisioned instance (the orphan
// reaper's input, §8).
const (
	LabelManaged = "solti_managed"
	LabelSession = "solti_session"
)

// Compute is the AWS ComputeProvider (and the §7.4 stock-image
// resolver via SSM).
type Compute struct {
	Region string
	// Creds are the ambient credentials; production constructors always
	// set them (NewCompute / provider.Compute). Contract tests inject a
	// static pair.
	Creds *Credentials
	// HTTPClient overrides the client (tests); nil = 30s default.
	HTTPClient *http.Client
	// ec2Base/ssmBase are the API roots incl. scheme (tests swap in
	// httptest servers; empty = the real regional endpoints).
	ec2Base string
	ssmBase string
	// now is the clock seam (tests).
	now func() time.Time
}

// NewCompute builds the provider against the real regional endpoints
// with ambient credentials (§3 decision B-3).
func NewCompute(ctx context.Context, region string) (*Compute, error) {
	creds, err := ResolveCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if region == "" {
		region = "us-east-1"
	}
	return &Compute{Region: region, Creds: creds, now: time.Now}, nil
}

// Name implements ComputeProvider.
func (c *Compute) Name() compute.ProviderName { return compute.AWS }

// call POSTs a Query-protocol action to https://<host>/ and decodes the
// XML response.
func (c *Compute) call(ctx context.Context, service, host string, params url.Values, out any) error {
	if params.Get("Version") == "" {
		switch service {
		case "ssm":
			params.Set("Version", ssmVersion)
		default:
			params.Set("Version", ec2Version)
		}
	}
	body := params.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, host+"/", strings.NewReader(body))
	if err != nil {
		return fmt.Errorf("%w: build request: %v", compute.ErrProviderUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	now := c.now
	if now == nil {
		now = time.Now
	}
	signQueryRequest(req, []byte(body), c.creds(), c.Region, service, now())
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s %s: %v", compute.ErrProviderUnavailable, service, params.Get("Action"), err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("%w: read %s response: %v", compute.ErrProviderUnavailable, params.Get("Action"), err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return queryError(params.Get("Action"), resp.StatusCode, raw)
	}
	if out != nil {
		if err := xml.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("%w: decode %s response: %v", compute.ErrProviderUnavailable, params.Get("Action"), err)
		}
	}
	return nil
}

// creds resolves the injected-or-ambient credential pair.
func (c *Compute) creds() *Credentials {
	if c.Creds != nil {
		return c.Creds
	}
	// Production callers always inject; this resolves lazily for
	// test-constructed providers.
	c2, err := ResolveCredentials(context.Background())
	if err != nil {
		return &Credentials{AccessKeyID: "unresolved", SecretKey: "unresolved"}
	}
	c.Creds = c2
	return c2
}

// queryError converts an EC2/SSM error response into the provider error
// vocabulary: instance-not-found maps to ErrVMNotFound (idempotent
// teardown), everything else to ErrProviderUnavailable. Unparseable
// bodies surface verbatim (truncated) so operators see the real
// service complaint.
func queryError(action string, status int, body []byte) error {
	var errResp struct {
		Errors []struct {
			Code    string `xml:"Code"`
			Message string `xml:"Message"`
		} `xml:"Errors>Error"`
	}
	_ = xml.Unmarshal(body, &errResp)
	code, msg := "", ""
	if len(errResp.Errors) > 0 {
		code, msg = errResp.Errors[0].Code, errResp.Errors[0].Message
	}
	switch code {
	case "InvalidInstanceID.NotFound", "InvalidInstanceID":
		return fmt.Errorf("%w: %s: %s (%s)", compute.ErrVMNotFound, action, msg, code)
	}
	if msg == "" && len(body) > 0 {
		snippet := string(body)
		if len(snippet) > 256 {
			snippet = snippet[:256]
		}
		return fmt.Errorf("%w: %s: HTTP %d: %s", compute.ErrProviderUnavailable, action, status, snippet)
	}
	return fmt.Errorf("%w: %s: HTTP %d %s (%s)", compute.ErrProviderUnavailable, action, status, msg, code)
}

// --- EC2 XML response shapes (only the fields Solti reads) ---

type ec2Tag struct {
	Key   string `xml:"key"`
	Value string `xml:"value"`
}

type ec2Instance struct {
	InstanceID string `xml:"instanceId"`
	State      struct {
		Code int    `xml:"code"`
		Name string `xml:"name"`
	} `xml:"instanceState"`
	Placement struct {
		AvailabilityZone string `xml:"availabilityZone"`
	} `xml:"placement"`
	Tags []ec2Tag `xml:"tagSet>item"`
}

type runInstancesResponse struct {
	Instances []ec2Instance `xml:"instancesSet>item"`
}

type describeInstancesResponse struct {
	Reservations []struct {
		Instances []ec2Instance `xml:"instancesSet>item"`
	} `xml:"reservationSet>item"`
	NextToken string `xml:"nextToken"`
}

type describeAZsResponse struct {
	AvailabilityZones []struct {
		ZoneName string `xml:"zoneName"`
		State    string `xml:"zoneState"`
	} `xml:"availabilityZoneInfo>item"`
}

// tagList flattens + sorts tags (deterministic request shapes for the
// contract tests).
func tagList(m map[string]string) []tagKV {
	out := make([]tagKV, 0, len(m))
	for k, v := range m {
		out = append(out, tagKV{k, v})
	}
	sortTags(out)
	return out
}

type tagKV struct{ k, v string }

func sortTags(t []tagKV) {
	for i := 1; i < len(t); i++ {
		for j := i; j > 0 && t[j].k < t[j-1].k; j-- {
			t[j], t[j-1] = t[j-1], t[j]
		}
	}
}

// Provision implements ComputeProvider.
func (c *Compute) Provision(ctx context.Context, spec compute.VMSpec) (compute.VMRef, error) {
	labels := map[string]string{LabelManaged: "true", LabelSession: spec.SessionID}
	for k, v := range spec.Labels {
		labels[k] = v
	}
	p := url.Values{}
	p.Set("Action", "RunInstances")
	p.Set("MinCount", "1")
	p.Set("MaxCount", "1")
	p.Set("ImageId", spec.ImageRef)
	p.Set("InstanceType", spec.Size.Family)
	if spec.Zone != "" {
		p.Set("Placement.AvailabilityZone", spec.Zone)
	}
	p.Set("UserData", base64.StdEncoding.EncodeToString(spec.UserData))
	p.Set("BlockDeviceMapping.1.DeviceName", "/dev/sda1")
	p.Set("BlockDeviceMapping.1.Ebs.DeleteOnTermination", "true")
	p.Set("BlockDeviceMapping.1.Ebs.VolumeSize", strconv.Itoa(spec.DiskGB))
	p.Set("BlockDeviceMapping.1.Ebs.VolumeType", "gp3")
	if spec.Spot {
		p.Set("InstanceMarketOptions.MarketType", "spot")
		p.Set("InstanceMarketOptions.SpotOptions.SpotInstanceType", "one-time")
		p.Set("InstanceMarketOptions.SpotOptions.InstanceInterruptionBehavior", "terminate")
	}
	// Managed tags: the §8 orphan reaper's input. NO KeyName (port 22
	// never exists), NO IamInstanceProfile (workers receive no cloud
	// identity), NO security-group ingress rule (default-deny inbound).
	// ONE TagSpecification per resource type, N Tag.N entries inside.
	for i, tag := range tagList(labels) {
		p.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Key", i+1), tag.k)
		p.Set(fmt.Sprintf("TagSpecification.1.Tag.%d.Value", i+1), tag.v)
	}
	p.Set("TagSpecification.1.ResourceType", "instance")
	var out runInstancesResponse
	if err := c.call(ctx, "ec2", c.ec2Endpoint(), p, &out); err != nil {
		return compute.VMRef{}, err
	}
	if len(out.Instances) == 0 {
		return compute.VMRef{}, fmt.Errorf("%w: RunInstances returned no instances", compute.ErrProviderUnavailable)
	}
	inst := out.Instances[0]
	zone := inst.Placement.AvailabilityZone
	if zone == "" {
		zone = spec.Zone
	}
	return compute.VMRef{
		Provider:   compute.AWS,
		ProviderID: inst.InstanceID,
		// AWS has a single identifier space: the metadata server reports
		// the same i-… id the API returns (§7.2 binding compares equal).
		MetadataID: inst.InstanceID,
		Zone:       zone,
		Region:     c.Region,
	}, nil
}

// Status implements ComputeProvider.
func (c *Compute) Status(ctx context.Context, ref compute.VMRef) (compute.VMState, error) {
	inst, err := c.describeInstance(ctx, ref.ProviderID)
	if err != nil {
		return "", err
	}
	switch inst.State.Name {
	case "pending":
		return compute.StateProvisioning, nil
	case "running":
		return compute.StateRunning, nil
	case "shutting-down", "terminated", "stopping", "stopped":
		return compute.StateTerminated, nil
	default:
		return "", fmt.Errorf("%w: unknown EC2 instance state %q", compute.ErrProviderUnavailable, inst.State.Name)
	}
}

// describeInstance fetches one instance by id (missing → ErrVMNotFound).
func (c *Compute) describeInstance(ctx context.Context, id string) (*ec2Instance, error) {
	p := url.Values{}
	p.Set("Action", "DescribeInstances")
	p.Set("Filter.1.Name", "instance-id")
	p.Set("Filter.1.Value.1", id)
	var out describeInstancesResponse
	if err := c.call(ctx, "ec2", c.ec2Endpoint(), p, &out); err != nil {
		return nil, err
	}
	for _, res := range out.Reservations {
		for i := range res.Instances {
			if res.Instances[i].InstanceID == id {
				return &res.Instances[i], nil
			}
		}
	}
	return nil, fmt.Errorf("%w: instance %s", compute.ErrVMNotFound, id)
}

// Teardown implements ComputeProvider (idempotent, §3.2): a not-found
// instance is already gone and succeeds.
func (c *Compute) Teardown(ctx context.Context, ref compute.VMRef) error {
	p := url.Values{}
	p.Set("Action", "TerminateInstances")
	p.Set("InstanceId.1", ref.ProviderID)
	var out struct {
		Instances []struct {
			InstanceID string `xml:"instanceId"`
		} `xml:"instancesSet>item"`
	}
	if err := c.call(ctx, "ec2", c.ec2Endpoint(), p, &out); err != nil {
		if errors.Is(err, compute.ErrVMNotFound) {
			return nil // already gone — idempotent teardown
		}
		return err
	}
	return nil
}

// ListOrphans implements ComputeProvider: managed instances carrying
// ALL the given tags — the reaper sweep input (§8). Server-side filter
// on the managed tag, client-side re-filter on the rest (defense in
// depth, same pattern as the GCP provider), paginated.
func (c *Compute) ListOrphans(ctx context.Context, labels map[string]string) ([]compute.VMRef, error) {
	full := map[string]string{LabelManaged: "true"}
	for k, v := range labels {
		full[k] = v
	}
	var refs []compute.VMRef
	next := ""
	for {
		p := url.Values{}
		p.Set("Action", "DescribeInstances")
		p.Set("Filter.1.Name", "tag:"+LabelManaged)
		p.Set("Filter.1.Value.1", "true")
		// Only live instances are reaper input — EC2 lists terminated
		// instances for ~1 hour and they are gone forever.
		p.Set("Filter.2.Name", "instance-state-name")
		p.Set("Filter.2.Value.1", "pending")
		p.Set("Filter.2.Value.2", "running")
		p.Set("Filter.2.Value.3", "stopping")
		p.Set("Filter.2.Value.4", "stopped")
		p.Set("MaxResults", "500")
		if next != "" {
			p.Set("NextToken", next)
		}
		var out describeInstancesResponse
		if err := c.call(ctx, "ec2", c.ec2Endpoint(), p, &out); err != nil {
			return nil, err
		}
		for _, res := range out.Reservations {
			for _, inst := range res.Instances {
				if !instanceHasAllTags(inst, full) {
					continue
				}
				refs = append(refs, compute.VMRef{
					Provider:   compute.AWS,
					ProviderID: inst.InstanceID,
					Zone:       inst.Placement.AvailabilityZone,
					Region:     c.Region,
				})
			}
		}
		if out.NextToken == "" {
			break
		}
		next = out.NextToken
	}
	return refs, nil
}

// instanceHasAllTags re-filters an instance's tags client-side (the
// API-side filter only carried the managed tag).
func instanceHasAllTags(inst ec2Instance, want map[string]string) bool {
	for k, v := range want {
		found := false
		for _, t := range inst.Tags {
			if t.Key == k && t.Value == v {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// ListZones implements the router.ZoneLister capability (§3.5): the
// region's available zones.
func (c *Compute) ListZones(ctx context.Context, region string) ([]string, error) {
	p := url.Values{}
	p.Set("Action", "DescribeAvailabilityZones")
	p.Set("Filter.1.Name", "region-name")
	p.Set("Filter.1.Value.1", region)
	p.Set("Filter.2.Name", "state")
	p.Set("Filter.2.Value.1", "available")
	var out describeAZsResponse
	if err := c.call(ctx, "ec2", c.ec2Endpoint(), p, &out); err != nil {
		return nil, err
	}
	var zones []string
	for _, az := range out.AvailabilityZones {
		zones = append(zones, az.ZoneName)
	}
	return zones, nil
}

// ec2Endpoint resolves the (test-overridable) EC2 root.
func (c *Compute) ec2Endpoint() string {
	if c.ec2Base != "" {
		return c.ec2Base
	}
	return "https://" + fmt.Sprintf(defaultEC2Host, c.Region)
}

// ssmEndpoint resolves the (test-overridable) SSM root.
func (c *Compute) ssmEndpoint(region string) string {
	if c.ssmBase != "" {
		return c.ssmBase
	}
	return "https://" + fmt.Sprintf(defaultSSMHost, region)
}

// StockImage resolves the Ubuntu 24.04 AMI for the region via the
// public SSM parameter (§7.4; lives here because it shares the SigV4
// machinery — the ImageBaker delegates to it). SSM speaks the AWS JSON
// protocol (X-Amz-Target), not the EC2 Query protocol.
func (c *Compute) StockImage(ctx context.Context, region string) (string, error) {
	body, err := json.Marshal(map[string]any{"Name": stockAMISSMParam, "WithDecryption": false})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.ssmEndpoint(region)+"/", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("%w: build SSM request: %v", compute.ErrProviderUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "AmazonSSM.GetParameter")
	now := c.now
	if now == nil {
		now = time.Now
	}
	signJSONRequest(req, body, c.creds(), region, "ssm", now())
	client := c.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: ssm GetParameter: %v", compute.ErrProviderUnavailable, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", fmt.Errorf("%w: read ssm response: %v", compute.ErrProviderUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: ssm GetParameter: HTTP %d: %s", compute.ErrProviderUnavailable, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		Parameter struct {
			Name  string `json:"Name"`
			Value string `json:"Value"`
		} `json:"Parameter"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("%w: decode ssm GetParameter: %v", compute.ErrProviderUnavailable, err)
	}
	if out.Parameter.Value == "" {
		return "", fmt.Errorf("%w: SSM parameter %s returned an empty AMI id", compute.ErrProviderUnavailable, stockAMISSMParam)
	}
	return out.Parameter.Value, nil
}
