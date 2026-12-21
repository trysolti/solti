package solticli

import "errors"

// openBrowserCmd is the platform opener shim: this build reports
// unsupported and the login flow falls back to printing the URL for the
// user (handled in Run). Platform-specific openers land with the W3 CLI
// pass.
func openBrowserCmd(_ string) (string, error) {
	return "", errors.New("browser opening not wired in this build — open the URL manually")
}
