//go:build e2e

package app

import (
	"net/url"
	"os"
	"strings"
)

func init() {
	endpoint := strings.TrimSpace(os.Getenv("COUNTRIES_E2E_UPDATER_URL"))
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Scheme != "https" || (parsed.Hostname() != "localhost" && parsed.Hostname() != "127.0.0.1") || parsed.Port() == "" || parsed.User != nil {
		return
	}
	updaterReleaseURL = endpoint
}
