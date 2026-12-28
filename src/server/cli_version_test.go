package server

import "testing"

func TestValidCLIMinVersionMatchesPublishedFormat(t *testing.T) {
	for _, test := range []struct {
		name      string
		minimum   string
		published string
		want      bool
	}{
		{"stable", "1.2.3", "1.2.4", true},
		{"stable beta mismatch", "1.2.3", "1.2.4-beta", false},
		{"beta semver", "1.2.3-beta", "1.2.4-beta", true},
		{"beta timestamp", "20261226000001-beta", "20261226000002-beta", true},
		{"beta format mismatch", "1.2.3-beta", "20261226000002-beta", false},
		{"devel exact format", "abcdef0", "1234567", true},
		{"invalid devel", "not-a-version", "1234567", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			published := map[string]cliBinary{"linux-amd64": {version: test.published}}
			if got := validCLIMinVersion(test.minimum, published); got != test.want {
				t.Fatalf("validCLIMinVersion(%q, %q) = %t, want %t", test.minimum, test.published, got, test.want)
			}
		})
	}
	if validCLIMinVersion("1.2.3", nil) {
		t.Fatal("minimum version was accepted without a published artifact")
	}
	if validCLIMinVersion("1.2.3", map[string]cliBinary{
		"linux-amd64":   {version: "1.2.4"},
		"windows-amd64": {version: "20261226000002-beta"},
	}) {
		t.Fatal("minimum version was accepted when published artifacts have different formats")
	}
}
