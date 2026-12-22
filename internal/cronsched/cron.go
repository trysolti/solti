// Package cronsched implements the §9 cron-schedule surface shared by
// solti-api (definition validation, §9.3) and solti-scheduler
// (next_run_at recompute, §9.2):
//
//   - 5-field cron expressions (minute hour dom month dow) parsed with
//     robfig/cron/v3 — DST-safe SpecSchedule semantics.
//   - IANA timezones (schedule_tz, default UTC); the tz database is
//     embedded via time/tzdata so scratch containers resolve names like
//     Asia/Seoul.
//   - The template linkage marker ("cron" key) that ties a spawned
//     agent_session to its cron definition + run (§9.1 "labels
//     cron_session_id/cron_run_id" — stored in the template copy AND
//     mirrored onto the provider VM labels at provisioning).
package cronsched

import (
	"encoding/json"
	"fmt"
	"time"

	// Embed the IANA tz database: the compose/helm images are distroless
	// alpine/scratch without /usr/share/zoneinfo.
	_ "time/tzdata"

	"github.com/robfig/cron/v3"
)

// parser is the §9.2 5-field cron parser (no second field, no
// descriptors — the spec fixes "5-field cron expr").
var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// Schedule is a parsed cron expression bound to its timezone.
type Schedule struct {
	sched cron.Schedule
	loc   *time.Location
}

// Parse validates expr in tz (§9.3: "cron expr must parse in
// schedule_tz") and returns the tz-bound schedule. Empty tz = UTC.
func Parse(expr, tz string) (*Schedule, error) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("cronsched: unknown timezone %q", tz)
	}
	s, err := parser.Parse(expr)
	if err != nil {
		return nil, fmt.Errorf("cronsched: invalid cron expression %q: %v", expr, err)
	}
	// Bind the definition timezone (robfig evaluates Next in the
	// SpecSchedule's Location; the bare 5-field parser defaults to
	// time.Local).
	if spec, ok := s.(*cron.SpecSchedule); ok {
		spec.Location = loc
	}
	return &Schedule{sched: s, loc: loc}, nil
}

// Next returns the next activation strictly after t, DST-safe in the
// schedule timezone (§9.2: recomputed from the cron expression in
// schedule_tz after every tick).
func (s *Schedule) Next(after time.Time) time.Time {
	return s.sched.Next(after)
}

// Location returns the schedule timezone.
func (s *Schedule) Location() *time.Location { return s.loc }

// --- template linkage (§9.1 cron_session_id / cron_run_id labels) ---

// TemplateCronKey is the reserved template key carrying the spawn
// linkage. It is embedded at spawn time by the spawner (scheduler
// CronPass / api trigger) and read by the scheduler (VM labels), the
// API (§7.2 bundle prompt strip + auto-dispatch) and the gateway.
const TemplateCronKey = "cron"

// CronRefs is the linkage carried in a spawned session's template.
type CronRefs struct {
	SessionID string `json:"session_id"` // cron_agent_sessions.id
	RunID     string `json:"run_id"`     // cron_agent_session_runs.id
}

// EmbedCronRefs copies template and sets the cron linkage key
// (overwriting any pre-existing marker — definitions never carry one).
func EmbedCronRefs(template json.RawMessage, refs CronRefs) (json.RawMessage, error) {
	var tpl map[string]json.RawMessage
	if err := json.Unmarshal(template, &tpl); err != nil {
		return nil, fmt.Errorf("cronsched: template copy: %w", err)
	}
	raw, err := json.Marshal(refs)
	if err != nil {
		return nil, err
	}
	tpl[TemplateCronKey] = raw
	return json.Marshal(tpl)
}

// ParseCronRefs extracts the linkage marker; ok=false for plain
// (non-cron) sessions whose templates never carry the key.
func ParseCronRefs(template json.RawMessage) (CronRefs, bool) {
	var tpl struct {
		Cron CronRefs `json:"cron"`
	}
	if err := json.Unmarshal(template, &tpl); err != nil {
		return CronRefs{}, false
	}
	if tpl.Cron.SessionID == "" || tpl.Cron.RunID == "" {
		return CronRefs{}, false
	}
	return tpl.Cron, true
}

// StripPrompt copies template without the prompt field — the §7.2
// bootstrap bundle of a cron session (§9.1: the prompt is NOT delivered
// at spawn; it auto-dispatches on tunnel connect via the gateway's
// solti:dispatch control frame).
func StripPrompt(template json.RawMessage) (json.RawMessage, error) {
	var tpl map[string]json.RawMessage
	if err := json.Unmarshal(template, &tpl); err != nil {
		return nil, fmt.Errorf("cronsched: template copy: %w", err)
	}
	delete(tpl, "prompt")
	return json.Marshal(tpl)
}

// --- §9.1 transcript layout ---

// CronTranscriptKey is the chat.jsonl object key of a cron run relative
// to the project workspace root: {workspace}/cron-runs/{runId}/chat.jsonl.
// It lives OUTSIDE the per-run workspace prefix so ephemeral cleanup
// never deletes a transcript.
func CronTranscriptKey(runID string) string {
	return "cron-runs/" + runID + "/chat.jsonl"
}

// SessionWorkspacePrefix is a session's (or cron run's) workspace root
// relative to the project workspace prefix — fresh per run in
// ephemeral mode (§9.1), deleted after post-run sync.
func SessionWorkspacePrefix(sessionID string) string {
	return sessionID
}
