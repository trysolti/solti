// `solti cron` — cron agent session management from the CLI (solti-oss
// spec §9.3 REST surface): add/list/show/rm/pause/resume/trigger/runs.
// Output is human-readable tables; --json prints the raw API shapes.
package solticli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// CronOptions carries one `solti cron <sub>` invocation.
type CronOptions struct {
	Sub     string
	Args    []string
	APIURL  string // --api-url override (default: stored credentials)
	Org     string // --org (default: first org in /v1/me/summary)
	Project string // --project (default: first project)
	JSONOut bool   // --json
	Stdout  *os.File
	Stderr  *os.File
}

// ParseCronArgs splits the subcommand from its flags.
func ParseCronArgs(args []string) (*CronOptions, error) {
	if len(args) == 0 {
		return nil, fmt.Errorf("cron: a subcommand is required (add|list|show|rm|pause|resume|trigger|runs)")
	}
	opts := &CronOptions{Sub: args[0], Stdout: os.Stdout, Stderr: os.Stderr}
	fs := flag.NewFlagSet("cron "+args[0], flag.ContinueOnError)
	fs.StringVar(&opts.APIURL, "api-url", "", "solti-api base URL (default: the logged-in deployment)")
	fs.StringVar(&opts.Org, "org", "", "org id or slug (default: first org)")
	fs.StringVar(&opts.Project, "project", "", "project id or slug (default: first project)")
	fs.BoolVar(&opts.JSONOut, "json", false, "print raw JSON instead of tables")
	if err := fs.Parse(args[1:]); err != nil {
		return nil, err
	}
	opts.Args = fs.Args()
	return opts, nil
}

// RunCron executes one cron subcommand against the stored credentials.
func RunCron(ctx context.Context, opts *CronOptions) error {
	creds := Credentials{APIURL: opts.APIURL}
	if creds.APIURL == "" {
		path, err := CredentialsPath()
		if err != nil {
			return err
		}
		creds, err = LoadCredentials(path)
		if err != nil {
			return err
		}
	}
	if creds.AccessToken == "" {
		return fmt.Errorf("solti cron: no stored access token — run `solti login` first")
	}
	client := NewClient(creds)

	org, proj, err := client.ResolveScope(ctx, opts.Org, opts.Project)
	if err != nil {
		return fmt.Errorf("solti cron: resolve scope: %w", err)
	}

	switch opts.Sub {
	case "add":
		return runCronAdd(ctx, client, opts, org, proj)
	case "list":
		return runCronList(ctx, client, opts, org, proj)
	case "show":
		return runCronShow(ctx, client, opts, org, proj)
	case "rm", "delete":
		return runCronRm(ctx, client, opts, org, proj)
	case "pause":
		return runCronSetEnabled(ctx, client, opts, org, proj, false)
	case "resume":
		return runCronSetEnabled(ctx, client, opts, org, proj, true)
	case "trigger":
		return runCronTrigger(ctx, client, opts, org, proj)
	case "runs":
		return runCronRuns(ctx, client, opts, org, proj)
	default:
		return fmt.Errorf("solti cron: unknown subcommand %q (add|list|show|rm|pause|resume|trigger|runs)", opts.Sub)
	}
}

func jsonOut(opts *CronOptions, v any) error {
	enc := json.NewEncoder(opts.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func cronTable(opts *CronOptions, sessions []CronSession) {
	w := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tSCHEDULE\tTZ\tENABLED\tNEXT RUN\tSKIPPED")
	for _, c := range sessions {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%v\t%s\t%d\n",
			c.ID, c.Name, c.ScheduleCron, c.ScheduleTZ, c.Enabled,
			c.NextRunAt.Format(time.RFC3339), c.SkippedCount)
	}
	_ = w.Flush()
}

func runCronAdd(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	fs := flag.NewFlagSet("cron add", flag.ExitOnError)
	name := fs.String("name", "", "definition name (unique per project, required)")
	schedule := fs.String("schedule", "", "5-field cron expression, e.g. */5 * * * * (required)")
	tz := fs.String("tz", "UTC", "IANA timezone for the schedule")
	prompt := fs.String("prompt", "", "session prompt (required)")
	image := fs.String("image", "", "worker image ref")
	timeout := fs.Int("timeout", 3600, "session timeout seconds [60, 86400]")
	policy := fs.String("policy", "forbid", "concurrency policy: forbid|allow|replace")
	workspace := fs.String("workspace", "ephemeral", "workspace mode: ephemeral|persistent")
	webhook := fs.String("webhook", "", "completion webhook URL")
	var envPairs envList
	fs.Var(&envPairs, "env", "session env var key=value (repeatable)")
	if err := fs.Parse(opts.Args); err != nil {
		return err
	}
	if *name == "" || *schedule == "" || *prompt == "" {
		return fmt.Errorf("solti cron add: --name, --schedule and --prompt are required")
	}
	req := CronCreateRequest{
		Name:              *name,
		ScheduleCron:      *schedule,
		ScheduleTZ:        *tz,
		ConcurrencyPolicy: *policy,
		WorkspaceMode:     *workspace,
		WebhookURL:        *webhook,
		Template: AgentSessionTemplate{
			Prompt:         *prompt,
			Image:          *image,
			Env:            envPairs.m,
			TimeoutSeconds: *timeout,
		},
	}
	sess, secret, err := client.CronCreate(ctx, org, proj, req)
	if err != nil {
		return err
	}
	if opts.JSONOut {
		return jsonOut(opts, map[string]any{"session": sess, "webhook_secret": secret})
	}
	fmt.Fprintf(opts.Stdout, "created cron session %s (%s)\n  schedule: %s (%s) → next run %s\n",
		sess.Name, sess.ID, sess.ScheduleCron, sess.ScheduleTZ, sess.NextRunAt.Format(time.RFC3339))
	if secret != "" {
		fmt.Fprintf(opts.Stdout, "  webhook secret (shown ONCE): %s\n", secret)
	}
	return nil
}

// envList collects repeated --env key=value flags.
type envList struct {
	m map[string]string
}

func (e *envList) String() string { return "" }

func (e *envList) Set(v string) error {
	k, val, ok := strings.Cut(v, "=")
	if !ok {
		return fmt.Errorf("--env expects key=value, got %q", v)
	}
	if e.m == nil {
		e.m = map[string]string{}
	}
	e.m[k] = val
	return nil
}

func runCronList(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	sessions, err := client.CronList(ctx, org, proj)
	if err != nil {
		return err
	}
	if opts.JSONOut {
		return jsonOut(opts, sessions)
	}
	if len(sessions) == 0 {
		fmt.Fprintln(opts.Stdout, "no cron sessions (add one with: solti cron add --name … --schedule … --prompt …)")
		return nil
	}
	cronTable(opts, sessions)
	return nil
}

func runCronShow(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	if len(opts.Args) != 1 {
		return fmt.Errorf("solti cron show: exactly one cron session id is required")
	}
	sess, err := client.CronGet(ctx, org, proj, opts.Args[0])
	if err != nil {
		return err
	}
	if opts.JSONOut {
		return jsonOut(opts, sess)
	}
	fmt.Fprintf(opts.Stdout, "%s (%s)\n  schedule: %s (%s) → next run %s\n  policy: %s · workspace: %s · enabled: %v\n  skipped: %d · created: %s\n",
		sess.Name, sess.ID, sess.ScheduleCron, sess.ScheduleTZ,
		sess.NextRunAt.Format(time.RFC3339), sess.ConcurrencyPolicy,
		sess.WorkspaceMode, sess.Enabled, sess.SkippedCount,
		sess.CreatedAt.Format(time.RFC3339))
	if sess.WebhookURL != "" {
		fmt.Fprintf(opts.Stdout, "  webhook: %s\n", sess.WebhookURL)
	}
	return nil
}

func runCronRm(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	if len(opts.Args) != 1 {
		return fmt.Errorf("solti cron rm: exactly one cron session id is required")
	}
	if err := client.CronDelete(ctx, org, proj, opts.Args[0]); err != nil {
		return err
	}
	fmt.Fprintf(opts.Stdout, "deleted cron session %s (active runs canceled, schedule disabled)\n", opts.Args[0])
	return nil
}

func runCronSetEnabled(ctx context.Context, client *Client, opts *CronOptions, org, proj string, enabled bool) error {
	if len(opts.Args) != 1 {
		return fmt.Errorf("solti cron %s: exactly one cron session id is required", opts.Sub)
	}
	sess, err := client.CronSetEnabled(ctx, org, proj, opts.Args[0], enabled)
	if err != nil {
		return err
	}
	state := "paused"
	if enabled {
		state = "resumed"
	}
	fmt.Fprintf(opts.Stdout, "%s cron session %s (next run %s)\n", state, sess.ID, sess.NextRunAt.Format(time.RFC3339))
	return nil
}

func runCronTrigger(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	if len(opts.Args) != 1 {
		return fmt.Errorf("solti cron trigger: exactly one cron session id is required")
	}
	run, err := client.CronTrigger(ctx, org, proj, opts.Args[0])
	if err != nil {
		return err
	}
	if opts.JSONOut {
		return jsonOut(opts, run)
	}
	fmt.Fprintf(opts.Stdout, "triggered run %s → session %s (state %s)\n", run.ID, run.AgentSessionID, run.State)
	return nil
}

func runTable(opts *CronOptions, runs []CronRun) {
	w := tabwriter.NewWriter(opts.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tSESSION\tTRIGGER\tSTATE\tLIVE STATE\tSTARTED\tFINISHED")
	for _, r := range runs {
		started, finished := "—", "—"
		if r.StartedAt != nil {
			started = r.StartedAt.Format(time.RFC3339)
		}
		if r.FinishedAt != nil {
			finished = r.FinishedAt.Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.ID, r.AgentSessionID, r.Trigger, r.State, r.AgentSessionState, started, finished)
	}
	_ = w.Flush()
}

func runCronRuns(ctx context.Context, client *Client, opts *CronOptions, org, proj string) error {
	if len(opts.Args) != 1 {
		return fmt.Errorf("solti cron runs: exactly one cron session id is required")
	}
	runs, err := client.CronRuns(ctx, org, proj, opts.Args[0])
	if err != nil {
		return err
	}
	if opts.JSONOut {
		return jsonOut(opts, runs)
	}
	if len(runs) == 0 {
		fmt.Fprintln(opts.Stdout, "no runs yet")
		return nil
	}
	runTable(opts, runs)
	return nil
}
