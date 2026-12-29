// §7.5 artifact channel: images/files captured from agent stream-json
// are uploaded as objects (never inline base64 in chat.jsonl) through
// presigned PUTs minted by POST /internal/vm/artifact.

package harness

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
)

// Artifacts uploads §7.5 blobs under the session's artifacts prefix.
type Artifacts struct {
	cb     *Callbacks
	prefix string // bundle.ArtifactsPrefix ("" → uploads unavailable)

	mu      sync.Mutex
	used    map[string]bool // requested names already claimed this run
	counter int
}

// NewArtifacts builds the uploader; prefix empty disables uploads
// (callers degrade to text placeholder blocks).
func NewArtifacts(cb *Callbacks, prefix string) *Artifacts {
	return &Artifacts{cb: cb, prefix: prefix, used: map[string]bool{}}
}

// Available reports whether the artifact channel exists.
func (a *Artifacts) Available() bool { return a != nil && a.prefix != "" }

// Upload pushes one blob and returns the object ref for the block.
// Names are sanitized; collisions get a suffix so two captured images
// never overwrite one object.
func (a *Artifacts) Upload(ctx context.Context, name, mime string, data []byte) (string, error) {
	if !a.Available() {
		return "", fmt.Errorf("harness: artifact channel unavailable")
	}
	key := a.claimName(name, mime)
	putURL, ref, err := a.cb.ArtifactURL(ctx, key, mime)
	if err != nil {
		return "", err
	}
	if err := a.cb.PutObject(ctx, putURL, data, mime); err != nil {
		return "", err
	}
	return ref, nil
}

// claimName sanitizes and dedupes an artifact object name.
func (a *Artifacts) claimName(name, mime string) string {
	base := sanitizeArtifactName(name)
	a.mu.Lock()
	defer a.mu.Unlock()
	key := base
	for a.used[key] {
		a.counter++
		key = stem(base) + "-" + itoa(a.counter) + ext(base)
	}
	a.used[key] = true
	return key
}

// sanitizeArtifactName keeps [A-Za-z0-9._-], strips path fragments and
// bounds the length; empty/unusable names get a random stem.
func sanitizeArtifactName(name string) string {
	name = strings.TrimSpace(name)
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			b.WriteRune(r)
		}
	}
	clean := strings.Trim(b.String(), ".-")
	if clean == "" {
		clean = "artifact-" + randomHex(4)
	}
	if len(clean) > 120 {
		clean = clean[len(clean)-120:]
	}
	return clean
}

func stem(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}

func ext(name string) string {
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[i:]
	}
	return ""
}

func randomHex(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}
