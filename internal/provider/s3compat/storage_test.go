package s3compat

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/solti-oss/solti/internal/provider/storage"
)

func newTestStorage(t *testing.T, endpoint string) *Storage {
	t.Helper()
	s, err := New(Config{
		Endpoint:  endpoint,
		Bucket:    "solti-test",
		Prefix:    "ws",
		AccessKey: "AKIDEXAMPLE",
		SecretKey: "verysecretkey0123456789abcdef0123456789",
		Region:    "us-east-1",
		Now:       func() time.Time { return time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC) },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{Bucket: "b", AccessKey: "a", SecretKey: "s"}); err == nil {
		t.Fatal("missing endpoint must fail")
	}
	if _, err := New(Config{Endpoint: "http://x:9000", AccessKey: "a", SecretKey: "s"}); err == nil {
		t.Fatal("missing bucket must fail")
	}
	if _, err := New(Config{Endpoint: "http://x:9000", Bucket: "b", SecretKey: "s"}); err == nil {
		t.Fatal("missing access key must fail")
	}
}

// TestPresignSignatureVerifies recomputes the SigV4 signature with an
// independent formula (the AWS spec chain) and checks the URL shape.
func TestPresignSignatureVerifies(t *testing.T) {
	s := newTestStorage(t, "http://objectstore:9000")
	ttl := 30 * time.Minute
	got, err := s.presign(http.MethodGet, "solti-test", "ws/p1/workspace.tgz", ttl)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "http" || u.Host != "objectstore:9000" || u.Path != "/solti-test/ws/p1/workspace.tgz" {
		t.Fatalf("url = %q", got)
	}
	q := u.Query()
	if q.Get("X-Amz-Algorithm") != "AWS4-HMAC-SHA256" ||
		!strings.HasPrefix(q.Get("X-Amz-Credential"), "AKIDEXAMPLE/20261222/us-east-1/s3/aws4_request") ||
		q.Get("X-Amz-Expires") != "1800" ||
		q.Get("X-Amz-SignedHeaders") != "host" ||
		q.Get("X-Amz-Signature") == "" {
		t.Fatalf("query = %v", q)
	}

	// Independent signature recomputation over the canonical request
	// (canonical headers block is \n-terminated → blank line before
	// SignedHeaders — SigV4 spec, botocore/AWS-SDK compatible).
	amzDate := "20261222T120000Z"
	canonical := strings.Join([]string{
		"GET",
		"/solti-test/ws/p1/workspace.tgz",
		"X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIDEXAMPLE%2F20261222%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=" + amzDate + "&X-Amz-Expires=1800&X-Amz-SignedHeaders=host",
		"host:objectstore:9000\n",
		"host",
		"UNSIGNED-PAYLOAD",
	}, "\n")
	sum := sha256.Sum256([]byte(canonical))
	sts := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate,
		"20261222/us-east-1/s3/aws4_request",
		hex.EncodeToString(sum[:]),
	}, "\n")
	mac := hmac.New(sha256.New, []byte("AWS4verysecretkey0123456789abcdef0123456789"))
	mac.Write([]byte("20261222"))
	k := mac.Sum(nil)
	mac = hmac.New(sha256.New, k)
	mac.Write([]byte("us-east-1"))
	k = mac.Sum(nil)
	mac = hmac.New(sha256.New, k)
	mac.Write([]byte("s3"))
	k = mac.Sum(nil)
	mac = hmac.New(sha256.New, k)
	mac.Write([]byte("aws4_request"))
	k = mac.Sum(nil)
	mac = hmac.New(sha256.New, k)
	mac.Write([]byte(sts))
	want := hex.EncodeToString(mac.Sum(nil))
	if q.Get("X-Amz-Signature") != want {
		t.Fatalf("signature = %q, want %q", q.Get("X-Amz-Signature"), want)
	}
}

func TestPresignTTLBounds(t *testing.T) {
	s := newTestStorage(t, "http://objectstore:9000")
	if _, err := s.presign(http.MethodPut, "b", "k", -time.Second); err == nil {
		t.Fatal("negative ttl must fail")
	}
	if _, err := s.presign(http.MethodPut, "b", "k", 8*24*time.Hour); err == nil {
		t.Fatal("ttl > 7d must fail (SigV4 max)")
	}
}

func TestEscapeKeyPathPreservesSlashesAndUnreserved(t *testing.T) {
	got := escapeKeyPath("ws/p-1_x.y~z/a b/ü.txt")
	if got != "ws/p-1_x.y~z/a%20b/%C3%BC.txt" {
		t.Fatalf("escapeKeyPath = %q", got)
	}
	if escapeKeyPath("") != "" {
		t.Fatal("empty path must stay empty")
	}
}

func TestCanonicalURI(t *testing.T) {
	if canonicalURI("") != "/" {
		t.Fatal("empty canonical uri must be /")
	}
	if canonicalURI("/a%20b/c") != "/a%20b/c" {
		t.Fatal("escaped path must round-trip")
	}
}

// TestEnsureWorkspaceCreatesBucket drives the tiny S3 surface (HEAD →
// 404, PUT bucket → 200, HEAD → 200).
func TestEnsureWorkspaceCreatesBucket(t *testing.T) {
	exists := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/solti-test":
			if exists {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPut && r.URL.Path == "/solti-test":
			exists = true
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	s := newTestStorage(t, srv.URL)
	loc, err := s.EnsureWorkspace(context.Background(), "proj-1")
	if err != nil {
		t.Fatalf("EnsureWorkspace: %v", err)
	}
	if loc.Bucket != "solti-test" || loc.Prefix != "ws/proj-1" {
		t.Fatalf("loc = %+v", loc)
	}
	// Second call takes the exists path.
	if _, err := s.EnsureWorkspace(context.Background(), "proj-1"); err != nil {
		t.Fatalf("second EnsureWorkspace: %v", err)
	}
}

func TestEnsureWorkspaceForbidden(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	s := newTestStorage(t, srv.URL)
	if _, err := s.EnsureWorkspace(context.Background(), "p"); err == nil || !strings.Contains(err.Error(), "forbidden") {
		t.Fatalf("err = %v, want forbidden hint", err)
	}
}

// TestDeletePrefixListsAndDeletes exercises the paginated list +
// multi-delete path against a stub that records the delete XML.
func TestDeletePrefixListsAndDeletes(t *testing.T) {
	var deleteXML string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			fmt.Fprint(w, `<?xml version="1.0"?><ListBucketResult>
				<IsTruncated>false</IsTruncated>
				<Contents><Key>ws/p/a.tgz</Key></Contents>
				<Contents><Key>ws/p/b.jsonl</Key></Contents>
			</ListBucketResult>`)
		case r.Method == http.MethodPost && r.URL.Query().Has("delete"):
			body := make([]byte, r.ContentLength)
			_, _ = r.Body.Read(body)
			deleteXML = string(body)
			fmt.Fprint(w, `<DeleteResult></DeleteResult>`)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	s := newTestStorage(t, srv.URL)
	if err := s.DeletePrefix(context.Background(), storage.Location{Bucket: "solti-test"}, "ws/p/"); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	for _, want := range []string{"<Key>ws/p/a.tgz</Key>", "<Key>ws/p/b.jsonl</Key>", "Quiet"} {
		if !strings.Contains(deleteXML, want) {
			t.Fatalf("delete body %q missing %q", deleteXML, want)
		}
	}
}

func TestDeletePrefixEmptyList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `<?xml version="1.0"?><ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	defer srv.Close()
	s := newTestStorage(t, srv.URL)
	if err := s.DeletePrefix(context.Background(), storage.Location{Bucket: "solti-test"}, "nothing/"); err != nil {
		t.Fatalf("DeletePrefix empty: %v", err)
	}
}

func TestSignHeaderAuthorizationShape(t *testing.T) {
	s := newTestStorage(t, "http://objectstore:9000")
	req, _ := http.NewRequest(http.MethodGet, "http://objectstore:9000/solti-test", nil)
	s.signHeader(req, emptyHash)
	auth := req.Header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261222/us-east-1/s3/aws4_request") {
		t.Fatalf("authorization = %q", auth)
	}
	if !strings.Contains(auth, "SignedHeaders=host;x-amz-content-sha256;x-amz-date") {
		t.Fatalf("authorization = %q", auth)
	}
	if req.Header.Get("X-Amz-Date") != "20261222T120000Z" {
		t.Fatalf("amz date = %q", req.Header.Get("X-Amz-Date"))
	}
}
