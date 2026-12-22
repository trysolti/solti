package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/compute"
)

func TestFixedRegionSpotRouterDefaults(t *testing.T) {
	prov := compute.NewFakeProvider(compute.GCP)
	r := NewFixedRegionSpotRouter(compute.GCP, "us-central1", true, &zoneListerStub{FakeProvider: prov, zones: []string{"us-central1-c", "us-central1-a", "us-central1-f"}})
	dec, err := r.Pick(context.Background(), PlacementRequest{ProjectID: "p", Size: compute.VMSize{Family: "e2-small"}})
	if err != nil {
		t.Fatalf("Pick error = %v", err)
	}
	if dec.Provider != compute.GCP || dec.Region != "us-central1" {
		t.Fatalf("decision provider/region = %s/%s", dec.Provider, dec.Region)
	}
	if !dec.Spot {
		t.Fatal("decision.Spot must follow deployment.vm.spot")
	}
	if dec.Source != SourceFixedRegionSpot {
		t.Fatalf("decision.Source = %q", dec.Source)
	}
	if string(dec.Note) == "" {
		t.Fatal("decision.Note must carry router metadata")
	}
	_ = prov
}

func TestFixedRegionSpotRouterRoundRobin(t *testing.T) {
	zones := []string{"us-central1-a", "us-central1-b", "us-central1-c"}
	r := NewFixedRegionSpotRouter(compute.GCP, "us-central1", false, &zoneListerStub{FakeProvider: compute.NewFakeProvider(compute.GCP), zones: zones})
	seen := map[string]int{}
	for i := 0; i < 6; i++ {
		dec, err := r.Pick(context.Background(), PlacementRequest{})
		if err != nil {
			t.Fatalf("Pick %d error = %v", i, err)
		}
		if dec.Spot {
			t.Fatal("decision.Spot must be false when deployment.vm.spot=false")
		}
		seen[dec.Zone]++
	}
	for _, z := range zones {
		if seen[z] != 2 {
			t.Fatalf("zone %s picked %d times, want 2 (round-robin)", z, seen[z])
		}
	}
}

func TestFixedRegionSpotRouterCachesZones(t *testing.T) {
	calls := 0
	lister := &zoneListerStub{FakeProvider: compute.NewFakeProvider(compute.GCP), zones: []string{"us-central1-a"}, onList: func() { calls++ }}
	r := NewFixedRegionSpotRouter(compute.GCP, "us-central1", true, lister)
	for i := 0; i < 5; i++ {
		if _, err := r.Pick(context.Background(), PlacementRequest{}); err != nil {
			t.Fatalf("Pick error = %v", err)
		}
	}
	if calls != 1 {
		t.Fatalf("ListZones called %d times, want 1 (10-min shortlist TTL cache, §3.5)", calls)
	}
}

func TestFixedRegionSpotRouterSpotCapacityOrdering(t *testing.T) {
	prov := compute.NewFakeProvider(compute.GCP)
	lister := &zoneListerStub{FakeProvider: prov, zones: []string{"us-central1-a", "us-central1-b", "us-central1-c"}}
	r := NewFixedRegionSpotRouter(compute.GCP, "us-central1", true, lister)
	// Attach a capacity probe: zone c strongest.
	r.prov = &capacityStub{zoneListerStub: lister, probe: map[string]float64{"us-central1-a": 0.1, "us-central1-b": 0.4, "us-central1-c": 0.9}}
	dec, err := r.Pick(context.Background(), PlacementRequest{})
	if err != nil {
		t.Fatalf("Pick error = %v", err)
	}
	if dec.Zone != "us-central1-c" {
		t.Fatalf("zone = %q, want capacity-signal winner us-central1-c", dec.Zone)
	}
}

type zoneListerStub struct {
	*compute.FakeProvider
	zones  []string
	err    error
	onList func()
}

func (z *zoneListerStub) ListZones(_ context.Context, _ string) ([]string, error) {
	if z.onList != nil {
		z.onList()
	}
	return z.zones, z.err
}

type capacityStub struct {
	*zoneListerStub
	probe map[string]float64
}

func (c *capacityStub) SpotCapacity(_ context.Context, _ string, _ compute.VMSize) (map[string]float64, error) {
	return c.probe, nil
}

func TestScarcityRouterIntraCloudHappyPath(t *testing.T) {
	client := &scarcityStub{recs: []Recommendation{
		{Provider: "gcp", Region: "us-central1", Zone: "us-central1-c", InstanceType: "e2-small", Spot: true, ExpectedCost: 0.008, Stability: 0.92},
	}}
	r := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", true, client)
	dec, err := r.Pick(context.Background(), PlacementRequest{Priority: "cost"})
	if err != nil {
		t.Fatalf("Pick error = %v", err)
	}
	if dec.Source != SourceScarcityIntra {
		t.Fatalf("source = %q", dec.Source)
	}
	if dec.Provider != compute.GCP || dec.Region != "us-central1" || !dec.Spot {
		t.Fatalf("decision = %+v", dec)
	}
	// The request must have been filtered to the host cloud (defense layer 1).
	if client.lastReq.Cloud != "gcp" {
		t.Fatalf("Recommend request cloud = %q, want gcp", client.lastReq.Cloud)
	}
}

func TestScarcityRouterRejectsCrossCloud(t *testing.T) {
	// The Scarcity API (hypothetically) suggests aws despite the gcp
	// filter — defense layer 2 rejects before use. Zero cross-cloud
	// routing, ever.
	client := &scarcityStub{recs: []Recommendation{
		{Provider: "aws", Region: "us-east-1", InstanceType: "t3.small", Spot: true, ExpectedCost: 0.005, Stability: 0.95},
	}}
	r := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", true, client)
	_, err := r.Pick(context.Background(), PlacementRequest{})
	if err == nil || !errors.Is(err, ErrNoPlacement) {
		t.Fatalf("Pick error = %v, want ErrNoPlacement", err)
	}
}

func TestScarcityRouterNoCandidatesAndDownAPI(t *testing.T) {
	r := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", true, &scarcityStub{recs: nil})
	if _, err := r.Pick(context.Background(), PlacementRequest{}); !errors.Is(err, ErrNoPlacement) {
		t.Fatalf("empty candidates error = %v", err)
	}
	r2 := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", true, &scarcityStub{err: errors.New("connection refused")})
	if _, err := r2.Pick(context.Background(), PlacementRequest{}); !errors.Is(err, ErrNoPlacement) {
		t.Fatalf("down api error = %v", err)
	}
}

func TestScarcityRouterCachesDecision(t *testing.T) {
	client := &scarcityStub{recs: []Recommendation{{Provider: "gcp", Region: "us-central1", Zone: "us-central1-a"}}}
	r := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", true, client)
	for i := 0; i < 4; i++ {
		if _, err := r.Pick(context.Background(), PlacementRequest{}); err != nil {
			t.Fatalf("Pick error = %v", err)
		}
	}
	if client.calls != 1 {
		t.Fatalf("scarcity called %d times, want 1 (10-min TTL cache)", client.calls)
	}
}

func TestScarcityRouterSpotFollowsDeployment(t *testing.T) {
	// Scarcity suggests spot even when deployment.vm.spot=false — the
	// deployment stays authoritative.
	client := &scarcityStub{recs: []Recommendation{{Provider: "gcp", Region: "us-central1", Spot: true}}}
	r := NewScarcityIntraCloudRouter(compute.GCP, "us-central1", false, client)
	dec, err := r.Pick(context.Background(), PlacementRequest{})
	if err != nil {
		t.Fatalf("Pick error = %v", err)
	}
	if dec.Spot {
		t.Fatal("decision.Spot must be false when deployment.vm.spot=false")
	}
}

type scarcityStub struct {
	recs    []Recommendation
	err     error
	calls   int
	lastReq RecommendRequest
}

func (s *scarcityStub) Recommend(_ context.Context, req RecommendRequest) ([]Recommendation, error) {
	s.calls++
	s.lastReq = req
	return s.recs, s.err
}

func TestHTTPScarcityClientContract(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		_ = readJSON(r, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"recommendations":[{"provider":"gcp","region":"us-central1","zone":"us-central1-b","instance_type":"e2-small","spot":true,"expected_cost":0.011,"stability":0.88}]}`)
	}))
	defer srv.Close()

	client := NewScarcityClient(srv.URL, "sk_fixture")
	recs, err := client.Recommend(context.Background(), RecommendRequest{Cloud: "gcp", Regions: []string{"us-central1"}, VCPU: 2, MemGB: 4})
	if err != nil {
		t.Fatalf("Recommend error = %v", err)
	}
	if gotPath != "/v1/recommend" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer sk_fixture" {
		t.Fatalf("auth = %q", gotAuth)
	}
	constraints, _ := gotBody["constraints"].(map[string]any)
	if constraints == nil || !reflect.DeepEqual(constraints["providers"], []any{"gcp"}) {
		t.Fatalf("constraints.providers = %v, want [gcp] (intra-cloud filter)", constraints)
	}
	if len(recs) != 1 || recs[0].Provider != "gcp" || recs[0].Zone != "us-central1-b" {
		t.Fatalf("recommendations = %+v", recs)
	}
}

func TestHTTPScarcityClientPing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"service":"scarcity"}`))
	}))
	defer srv.Close()
	client := NewScarcityClient(srv.URL, "sk_fixture")
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping error = %v", err)
	}
	client.HTTP.Timeout = 200 * time.Millisecond
	bad := NewScarcityClient("http://127.0.0.1:1", "sk_fixture")
	bad.HTTP = client.HTTP
	if err := bad.Ping(context.Background()); err == nil {
		t.Fatal("Ping against unreachable endpoint succeeded, want error")
	}
}

func TestShortlistCacheTTLExpiry(t *testing.T) {
	c := &memoryCache{entries: map[string]cacheEntry{}}
	now := time.Now()
	c.now = func() time.Time { return now }
	c.Set("k", []string{"z"}, 10*time.Minute)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("cache hit expected inside TTL")
	}
	now = now.Add(11 * time.Minute)
	if _, ok := c.Get("k"); ok {
		t.Fatal("cache hit expected to expire after TTL")
	}
}

func readJSON(r *http.Request, out any) error {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return err
	}
	return json.Unmarshal(body, out)
}
