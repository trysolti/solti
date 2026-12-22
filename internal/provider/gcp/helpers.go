package gcp

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strings"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

var errNoTokenSource = errors.New("gcp: ambient credentials carry no token source")

// oauthClient wraps a token source into an HTTP client.
func oauthClient(ts oauth2.TokenSource) *http.Client {
	return &http.Client{Transport: &oauth2.Transport{
		Source: ts,
		Base:   http.DefaultTransport,
	}}
}

func urlQueryEscape(s string) string { return url.QueryEscape(s) }

func sortStrings(s []string) { sort.Strings(s) }

// zoneFromURL extracts the zone name from a scoped-list key like
// "https://www.googleapis.com/compute/v1/projects/p/zones/us-central1-a".
func zoneFromURL(u string) string {
	i := strings.LastIndex(u, "/zones/")
	if i < 0 {
		return ""
	}
	return u[i+len("/zones/"):]
}

// regionOfZone strips the zone suffix: "us-central1-a" → "us-central1".
func regionOfZone(zone string) string {
	if i := strings.LastIndex(zone, "-"); i > 0 {
		return zone[:i]
	}
	return zone
}

// ambientTokenSource re-checks the ambient ADC (used by constructors
// of the storage/registry clients when no HTTP client is injected).
func ambientTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	creds, err := google.FindDefaultCredentials(ctx, scopeCloudPlatform)
	if err != nil {
		return nil, err
	}
	if creds.TokenSource == nil {
		return nil, errNoTokenSource
	}
	return creds.TokenSource, nil
}
