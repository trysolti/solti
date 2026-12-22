package cronsched

import (
	"encoding/json"
	"testing"
	"time"
)

func TestParseFiveFieldExpressions(t *testing.T) {
	for _, expr := range []string{"*/1 * * * *", "0 9 * * *", "30 4 1 * *", "15 2 * * 1-5"} {
		if _, err := Parse(expr, "UTC"); err != nil {
			t.Fatalf("Parse(%q) error = %v", expr, err)
		}
	}
	if _, err := Parse("not-a-cron", "UTC"); err == nil {
		t.Fatal("invalid expression accepted")
	}
	if _, err := Parse("* * * * *", "Mars/Olympus"); err == nil {
		t.Fatal("unknown timezone accepted")
	}
	// Empty tz defaults to UTC (§9.2 default).
	s, err := Parse("* * * * *", "")
	if err != nil || s.Location().String() != "UTC" {
		t.Fatalf("empty tz: %v %v", s.Location(), err)
	}
}

func TestNextRespectsTimezoneAndDST(t *testing.T) {
	// 9am daily in New York across the 2026 spring-forward boundary
	// (2026-03-08 02:00 EST → 03:00 EDT): 9am stays 9am wall clock.
	s, err := Parse("0 9 * * *", "America/New_York")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	after := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	next := s.Next(after)
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	local := next.In(ny)
	if local.Hour() != 9 || local.Minute() != 0 || local.Day() != 8 {
		t.Fatalf("next = %v (%s), want 2026-03-08 09:00 America/New_York", next, local)
	}
	if _, offset := local.Zone(); offset != -4*3600 {
		t.Fatalf("spring-forward offset = %d, want EDT (-4h)", offset)
	}
}

func TestCronRefsEmbedAndParse(t *testing.T) {
	tpl := json.RawMessage(`{"prompt":"hi","env":{}}`)
	refs := CronRefs{SessionID: "cs-1", RunID: "run-1"}
	embedded, err := EmbedCronRefs(tpl, refs)
	if err != nil {
		t.Fatalf("EmbedCronRefs: %v", err)
	}
	got, ok := ParseCronRefs(embedded)
	if !ok || got != refs {
		t.Fatalf("ParseCronRefs = %+v ok=%v", got, ok)
	}
	// Plain templates carry no marker.
	if _, ok := ParseCronRefs(tpl); ok {
		t.Fatal("plain template parsed as cron-linked")
	}
	// Embed overwrites a stale marker (definitions never ship one).
	stale, _ := EmbedCronRefs(embedded, CronRefs{SessionID: "cs-2", RunID: "run-2"})
	got2, ok := ParseCronRefs(stale)
	if !ok || got2.SessionID != "cs-2" {
		t.Fatalf("re-embed = %+v", got2)
	}
}

func TestStripPrompt(t *testing.T) {
	tpl := json.RawMessage(`{"prompt":"secret-prompt","image":"agent:1","cron":{"session_id":"c","run_id":"r"}}`)
	stripped, err := StripPrompt(tpl)
	if err != nil {
		t.Fatalf("StripPrompt: %v", err)
	}
	if _, ok := ParseCronRefs(stripped); !ok {
		t.Fatal("strip dropped the cron marker")
	}
	var check map[string]json.RawMessage
	if err := json.Unmarshal(stripped, &check); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if _, has := check["prompt"]; has {
		t.Fatal("prompt survived StripPrompt")
	}
	if string(check["image"]) != `"agent:1"` {
		t.Fatalf("image lost: %v", string(check["image"]))
	}
}

func TestTranscriptAndWorkspaceKeys(t *testing.T) {
	if got := CronTranscriptKey("run-9"); got != "cron-runs/run-9/chat.jsonl" {
		t.Fatalf("CronTranscriptKey = %q", got)
	}
	if got := SessionWorkspacePrefix("sess-9"); got != "sess-9" {
		t.Fatalf("SessionWorkspacePrefix = %q", got)
	}
}
