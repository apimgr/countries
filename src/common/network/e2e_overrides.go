//go:build e2e

package network

import (
	"net/url"
	"os"
	"strings"
)

func init() {
	configured := strings.TrimSpace(os.Getenv("COUNTRIES_E2E_PUBLIC_IP_URLS"))
	if configured == "" {
		return
	}
	configuredEndpoints := strings.Split(configured, ",")
	endpoints := make([]string, 0, len(configuredEndpoints))
	for _, configuredEndpoint := range configuredEndpoints {
		endpoint := strings.TrimSpace(configuredEndpoint)
		parsed, err := url.Parse(endpoint)
		if err != nil || parsed.Scheme != "http" || parsed.Port() == "" || parsed.User != nil || parsed.Path != "/public-ip" {
			return
		}
		if parsed.Hostname() != "127.0.0.1" && parsed.Hostname() != "::1" {
			return
		}
		endpoints = append(endpoints, endpoint)
	}
	publicIPProviders = endpoints
}
