// solti — the Solti CLI (solti-oss spec §2, §4). W2 ships `solti login`
// (PKCE loopback) and `solti version`; session/cron management and
// `solti bake-image` arrive with W3/W5.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/solti-oss/solti/cli/solticli"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	switch os.Args[1] {
	case "login":
		cmdLogin(os.Args[2:])
	case "logout":
		cmdLogout()
	case "cron":
		cmdCron(os.Args[2:])
	case "bake-image":
		cmdBakeImage(os.Args[2:])
	case "version":
		fmt.Printf("solti %s\n", version)
	case "help", "-h", "--help":
		usage()
	default:
		fmt.Fprintf(os.Stderr, "solti: unknown command %q\n\n", os.Args[1])
		usage()
		os.Exit(2)
	}
}

func usage() {
	fmt.Print(`solti — Solti Scheduler CLI

Usage:
  solti login [--api-url URL]   Log in via browser (PKCE loopback; tokens
                                go to the OS keychain, 0600-file fallback)
  solti logout                  Remove stored credentials (keychain + file)
  solti cron add                Create a cron agent session (§9.3)
      --name NAME               Definition name (required)
      --schedule CRON           5-field cron expression (required)
      --tz TZ                   IANA timezone (default UTC)
      --prompt TEXT             Session prompt (required)
      --image REF               Worker image ref
      --timeout SECONDS         Session timeout (default 3600)
      --policy P                forbid|allow|replace (default forbid)
      --workspace MODE          ephemeral|persistent (default ephemeral)
      --webhook URL             Completion webhook
      --env key=value           Session env (repeatable)
  solti cron list               List the project's cron sessions
  solti cron show ID            Show one cron session
  solti cron rm ID              Delete (disable + cancel active runs)
  solti cron pause ID           Pause the schedule
  solti cron resume ID          Resume the schedule
  solti cron trigger ID         Trigger a run now (§9.1 policies)
  solti cron runs ID            List a cron session's runs
      [--org ID] [--project ID] Scope overrides (default: first org/project)
      [--json]                  Raw JSON output
  solti bake-image              Bake the worker VM image via packer (§7.4)
      --cloud gcp|aws|azure     Target cloud (default: deployment.cloud)
      --region REGION           Bake region (default: deployment.region)
      --config PATH             Path to config.yaml (SOLTI_CONFIG)
      --family NAME             Image family (default solti-worker-1)
      --var key=val             Extra packer var (repeatable)
      --pin                     Record the produced image ref locally
  solti version                 Print the CLI version
  solti help                    Show this help

Environment:
  SOLTI_API_URL                 Default API URL for login
  SOLTI_CONFIG                  Default config path for bake-image
  SOLTI_VM_TOKEN / SOLTI_API_URL
                                soltivm-init pulls the one-time bootstrap
                                bundle (§7.2); see: soltivm-init --help
`)
}

func cmdBakeImage(args []string) {
	opts, err := solticli.ParseBakeImageArgs(args)
	if err != nil {
		os.Exit(2)
	}
	ref, err := solticli.RunBakeImage(context.Background(), opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "solti bake-image: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("image baked: %s\n", ref)
	if opts.Pin {
		fmt.Println("image pinned (see ~/.solti/image-pin.json)")
	}
}

func cmdLogout() {
	path, err := solticli.CredentialsPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "solti logout: %v\n", err)
		os.Exit(1)
	}
	if err := solticli.RemoveCredentials(path); err != nil {
		if os.IsNotExist(err) {
			fmt.Println("Not logged in.")
			return
		}
		fmt.Fprintf(os.Stderr, "solti logout: %v\n", err)
		os.Exit(1)
	}
	fmt.Println("Logged out (keychain entry and credential file removed).")
}

func cmdCron(args []string) {
	opts, err := solticli.ParseCronArgs(args)
	if err != nil {
		fmt.Fprintf(os.Stderr, "solti cron: %v\n", err)
		os.Exit(2)
	}
	if err := solticli.RunCron(context.Background(), opts); err != nil {
		fmt.Fprintf(os.Stderr, "solti cron %s: %v\n", opts.Sub, err)
		os.Exit(1)
	}
}

func cmdLogin(args []string) {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	apiURL := fs.String("api-url", os.Getenv("SOLTI_API_URL"), "solti-api base URL")
	if err := fs.Parse(args); err != nil {
		os.Exit(2)
	}
	flow := &solticli.LoginFlow{APIURL: *apiURL}
	res, err := flow.Run(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "solti login: %v\n", err)
		os.Exit(1)
	}
	path, err := solticli.CredentialsPath()
	if err != nil {
		fmt.Fprintf(os.Stderr, "solti login: %v\n", err)
		os.Exit(1)
	}
	creds := solticli.Credentials{
		APIURL:       strings.TrimRight(*apiURL, "/"),
		AccessToken:  res.AccessToken,
		RefreshToken: res.RefreshToken,
	}
	if !res.ExpiresAt.IsZero() {
		creds.ExpiresAt = res.ExpiresAt.Format("2006-01-02T15:04:05Z07:00")
	}
	if err := solticli.SaveCredentials(path, creds); err != nil {
		fmt.Fprintf(os.Stderr, "solti login: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Logged in (credentials saved to %s)\n", path)
}
