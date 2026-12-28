package server

import (
	"regexp"
	"strings"
	"time"
)

var (
	serverSemverPattern     = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)
	serverBetaSemverPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-beta$`)
	serverBetaTimePattern   = regexp.MustCompile(`^[0-9]{14}-beta$`)
	serverDevelPattern      = regexp.MustCompile(`^[0-9a-f]{7,12}$`)
)

func cliVersionFormat(value string) string {
	value = strings.TrimSpace(value)
	if serverDevelPattern.MatchString(value) {
		return "devel"
	}
	if serverBetaTimePattern.MatchString(value) {
		if _, err := time.Parse("20060102150405", strings.TrimSuffix(value, "-beta")); err == nil {
			return "beta-time"
		}
		return ""
	}
	if serverBetaSemverPattern.MatchString(value) {
		return "beta-semver"
	}
	if serverSemverPattern.MatchString(value) {
		return "stable"
	}
	return ""
}

func validCLIMinVersion(minimum string, published map[string]cliBinary) bool {
	minimumFormat := cliVersionFormat(minimum)
	if minimumFormat == "" || len(published) == 0 {
		return false
	}
	for _, artifact := range published {
		if cliVersionFormat(artifact.version) != minimumFormat {
			return false
		}
	}
	return true
}
