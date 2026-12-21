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
  solti login [--api-url URL]   Log in via browser (PKCE loopback)
  solti version                 Print the CLI version
  solti help                    Show this help

Environment:
  SOLTI_API_URL                 Default API URL for login
`)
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
