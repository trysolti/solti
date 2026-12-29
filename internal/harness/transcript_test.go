package harness

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTranscriptV2Envelope(t *testing.T) {
	var sb strings.Builder
	tr := NewTranscript(&sb)

	seq, err := tr.Append("user", []Block{TextBlock("Fix the failing test")}, nil)
	if err != nil {
		t.Fatalf("Append user: %v", err)
	}
	if seq != 1 {
		t.Fatalf("user seq = %d, want 1", seq)
	}
	usage := &Usage{
		Input: 1375, Output: 15, CacheRead: 0, CacheWrite: 0, Reasoning: 0, TotalTokens: 1390,
		Cost:       &Cost{Input: 0.00275, Output: 0.00015, Total: 0.0029, TotalFromProvider: false},
		Provenance: ProvenanceMeasured,
	}
	seq, err = tr.Append("assistant", []Block{
		TextBlock("The job failed on a stale lock file."),
		ImageBlock("sess-1/artifacts/shot.png", "image/png"),
		FileBlock("sess-1/artifacts/report.pdf", "report.pdf"),
	}, usage)
	if err != nil {
		t.Fatalf("Append assistant: %v", err)
	}
	if seq != 2 {
		t.Fatalf("assistant seq = %d, want 2", seq)
	}

	lines := strings.Split(strings.TrimSpace(sb.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("line count = %d, want 2", len(lines))
	}
	var first Line
	if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
		t.Fatalf("parse line 1: %v", err)
	}
	if first.FormatVersion != FormatVersion {
		t.Fatalf("format_version = %d, want %d", first.FormatVersion, FormatVersion)
	}
	if first.Role != "user" || first.Usage != nil || first.CreatedAt.IsZero() {
		t.Fatalf("user line envelope wrong: %+v", first)
	}
	if len(first.Content.Blocks) != 1 || first.Content.Blocks[0].Type != "text" || first.Content.Blocks[0].Text != "Fix the failing test" {
		t.Fatalf("user blocks wrong: %+v", first.Content.Blocks)
	}

	var second Line
	if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
		t.Fatalf("parse line 2: %v", err)
	}
	blocks := second.Content.Blocks
	if len(blocks) != 3 {
		t.Fatalf("assistant block count = %d, want 3", len(blocks))
	}
	if blocks[1].Type != "image" || blocks[1].Ref == "" || blocks[1].Mime != "image/png" {
		t.Fatalf("image block wrong: %+v", blocks[1])
	}
	if blocks[2].Type != "file" || blocks[2].Name != "report.pdf" {
		t.Fatalf("file block wrong: %+v", blocks[2])
	}
	u := second.Usage
	if u == nil || u.Provenance != "measured" {
		t.Fatalf("usage provenance = %+v, want measured", u)
	}
	if u.Input != 1375 || u.Output != 15 || u.TotalTokens != 1390 {
		t.Fatalf("usage tokens wrong: %+v", u)
	}
	if u.Cost == nil || u.Cost.Total != 0.0029 {
		t.Fatalf("usage cost wrong: %+v", u.Cost)
	}
	// The serialized usage must carry provenance + the pi token keys.
	var full struct {
		Usage map[string]any `json:"usage"`
	}
	if err := json.Unmarshal([]byte(lines[1]), &full); err != nil {
		t.Fatalf("reparse usage: %v", err)
	}
	for _, key := range []string{"input", "output", "cacheRead", "cacheWrite", "totalTokens", "provenance"} {
		if _, ok := full.Usage[key]; !ok {
			t.Fatalf("usage missing key %q: %v", key, full.Usage)
		}
	}
}

func TestEstimatedUsageProvenance(t *testing.T) {
	u := EstimatedUsage(80, 40)
	if u.Provenance != ProvenanceEstimated {
		t.Fatalf("provenance = %q, want estimated", u.Provenance)
	}
	if u.Input != 20 || u.Output != 10 || u.TotalTokens != 30 {
		t.Fatalf("estimate wrong: %+v", u)
	}
}
