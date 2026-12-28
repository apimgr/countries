package overlay

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTorKeyCandidateRoundTrip(t *testing.T) {
	secret, public, address, err := newTorKey()
	if err != nil {
		t.Fatalf("newTorKey(): %v", err)
	}
	if !validOnion(address) {
		t.Fatalf("generated invalid address %q", address)
	}
	dir := filepath.Join(t.TempDir(), "candidate")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeTorKeyFiles(dir, secret, public, address); err != nil {
		t.Fatalf("writeTorKeyFiles(): %v", err)
	}
	gotSecret, gotPublic, gotAddress, err := readTorKeyDirectory(dir)
	if err != nil {
		t.Fatalf("readTorKeyDirectory(): %v", err)
	}
	if string(secret) != string(gotSecret) || string(public) != string(gotPublic) || address != gotAddress {
		t.Fatal("Tor key round trip changed key material or address")
	}
}

func TestVanityPrefixValidation(t *testing.T) {
	for _, test := range []struct {
		prefix string
		want   bool
	}{
		{"a", true}, {"a2z7", true}, {"", false}, {"ABCDEFG", false}, {"a1", false}, {"abcdefg", false},
	} {
		if got := validVanityPrefix(test.prefix); got != test.want {
			t.Errorf("validVanityPrefix(%q) = %v, want %v", test.prefix, got, test.want)
		}
	}
}

func TestVanityStatusRetainsCompletedSearchProgress(t *testing.T) {
	manager := NewManager(Options{DataDir: t.TempDir()})
	secret, public, address, err := newTorKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.writeCandidate(secret, public, address); err != nil {
		t.Fatal(err)
	}
	manager.vanityLast = &VanityProgress{State: "found", Prefix: "abc", Workers: 2, Attempts: 17, Rate: 3.5, ElapsedSeconds: 4.8}
	status := manager.VanityStatus()
	if status.State != "found" || status.Prefix != "abc" || status.Workers != 2 || status.Attempts != 17 || status.Rate != 3.5 || status.ElapsedSeconds != 4.8 {
		t.Fatalf("completed vanity progress = %+v", status)
	}
	if len(status.Candidates) != 1 || status.Candidates[0] != address {
		t.Fatalf("completed vanity candidates = %v", status.Candidates)
	}
}
