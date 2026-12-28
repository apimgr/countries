package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/countries/src/testutil"
)

func TestInstallFailureRetainsStageAndCause(t *testing.T) {
	cause := errors.New("permission denied")
	err := installFailure("attempt_marker", cause)
	var installErr *InstallError
	if !errors.As(err, &installErr) || installErr.Stage != "attempt_marker" || !errors.Is(err, cause) {
		t.Fatalf("installFailure() = %#v, want staged wrapped cause", err)
	}
}

func TestCheckSelectsChannelAndIgnoresCurrentRelease(t *testing.T) {
	data := `[
{"tag_name":"v1.2.0","published_at":"2026-01-01T00:00:00Z","assets":[]},
{"tag_name":"20260102000000-beta","prerelease":true,"published_at":"2026-01-02T00:00:00Z","assets":[]},
{"tag_name":"devel","prerelease":true,"published_at":"2026-01-03T00:00:00Z","assets":[]}
]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, data)
	}))
	defer server.Close()

	for _, test := range []struct {
		branch  string
		current string
		epoch   int64
		want    string
	}{
		{branch: "stable", current: "1.1.0", want: "v1.2.0"},
		{branch: "beta", current: "20260101000000-beta", want: "20260102000000-beta"},
		{branch: "devel", current: "1.2.0", epoch: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC).Unix(), want: "devel"},
		{branch: "stable", current: "1.2.0", want: ""},
	} {
		release, err := Check(context.Background(), server.Client(), server.URL, test.branch, test.current, test.epoch)
		if err != nil {
			t.Fatalf("Check(%q) error = %v", test.branch, err)
		}
		got := ""
		if release != nil {
			got = release.TagName
		}
		if got != test.want {
			t.Errorf("Check(%q, %q) = %q, want %q", test.branch, test.current, got, test.want)
		}
	}
}

func TestCheckTreatsReleaseNotFoundAsNoUpdate(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	release, err := Check(context.Background(), server.Client(), server.URL, "stable", "1.0.0", 0)
	if err != nil || release != nil {
		t.Fatalf("Check() = (%+v, %v), want no release and no error", release, err)
	}
}

func TestReleaseChecksumFetchesTrustedChecksumForExactTag(t *testing.T) {
	binaryName := BinaryName("countries", "")
	binary := []byte("staged update")
	digest := sha256.Sum256(binary)
	checksum := hex.EncodeToString(digest[:])
	checksumURL := ""
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases":
			_, _ = fmt.Fprintf(w, `[{"tag_name":"v2.0.0","assets":[{"name":"sha256.txt","browser_download_url":%q}]}]`, checksumURL)
		case "/sha256.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", checksum, binaryName)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	checksumURL = server.URL + "/sha256.txt"

	got, err := ReleaseChecksum(context.Background(), server.Client(), server.URL+"/releases", "v2.0.0", binaryName)
	if err != nil || got != checksum {
		t.Fatalf("ReleaseChecksum() = (%q, %v), want %q", got, err, checksum)
	}
	if _, err := ReleaseChecksum(context.Background(), server.Client(), server.URL+"/releases", "v1.0.0", binaryName); err == nil {
		t.Fatal("ReleaseChecksum() succeeded for missing tag")
	}
	if _, err := ReleaseChecksum(context.Background(), server.Client(), "http://example.test/releases", "v2.0.0", binaryName); err == nil {
		t.Fatal("ReleaseChecksum() accepted a non-HTTPS metadata URL")
	}
}

func TestCheckWithDeferSelectsNewestMatureReleaseAndIgnoresDevelDeferral(t *testing.T) {
	data := `[
{"tag_name":"v1.2.0","published_at":"2026-09-01T00:00:00Z","assets":[]},
{"tag_name":"v1.3.0","published_at":"2026-11-20T00:00:00Z","assets":[]},
{"tag_name":"devel","prerelease":true,"published_at":"2026-11-21T00:00:00Z","assets":[]}
]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, data)
	}))
	defer server.Close()
	now := time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	release, err := CheckWithDefer(context.Background(), server.Client(), server.URL, "stable", "1.1.0", 0, 30, now)
	if err != nil || release == nil || release.TagName != "v1.2.0" {
		t.Fatalf("CheckWithDefer(stable) = (%+v, %v), want v1.2.0", release, err)
	}
	release, err = CheckWithDefer(context.Background(), server.Client(), server.URL, "devel", "1.1.0", time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC).Unix(), 30, now)
	if err != nil || release == nil || release.TagName != "devel" {
		t.Fatalf("CheckWithDefer(devel) = (%+v, %v), want devel", release, err)
	}
}

func TestReleaseSelectionUsesChannelOrdering(t *testing.T) {
	olderPublish := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	laterPublish := olderPublish.Add(24 * time.Hour)
	stable := selectRelease([]*Release{
		{TagName: "v1.9.0", PublishedAt: laterPublish},
		{TagName: "1.10.0", PublishedAt: olderPublish},
	}, "stable")
	if stable == nil || stable.TagName != "1.10.0" {
		t.Fatalf("stable selection = %+v, want highest stable SemVer", stable)
	}

	beta := selectRelease([]*Release{
		{TagName: "v2.0.0", PublishedAt: laterPublish},
		{TagName: "20260103000000-beta", Prerelease: true, PublishedAt: laterPublish.Add(time.Hour)},
		{TagName: "v2.1.0-beta", Prerelease: true, PublishedAt: laterPublish.Add(2 * time.Hour)},
	}, "beta")
	if beta == nil || beta.TagName != "v2.1.0-beta" {
		t.Fatalf("beta selection = %+v, want latest beta by format ordering then publication time", beta)
	}

	devel := selectRelease([]*Release{
		{TagName: "v3.0.0", PublishedAt: laterPublish},
		{TagName: "devel", Prerelease: true, PublishedAt: laterPublish.Add(time.Hour)},
	}, "devel")
	if devel == nil || devel.TagName != "devel" {
		t.Fatalf("devel selection = %+v, want newest published eligible candidate", devel)
	}
}

func TestUpdateComparisonUsesRunningReleaseMetadataAcrossFormats(t *testing.T) {
	currentPublished := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	current := []Release{{TagName: "v1.2.3", PublishedAt: currentPublished}}
	crossFormat := &Release{TagName: "20261121000000-beta", Prerelease: true, PublishedAt: currentPublished.Add(24 * time.Hour)}
	if !newerWithMetadata(crossFormat, &current, "1.2.3", currentPublished.Add(-48*time.Hour).Unix(), "beta") {
		t.Fatal("new timestamp beta was not compared against the running release publication time")
	}
	devel := &Release{TagName: "devel", Prerelease: true, PublishedAt: currentPublished.Add(30 * time.Minute)}
	if newerWithMetadata(devel, &current, "1.2.3", currentPublished.Add(-48*time.Hour).Unix(), "devel") {
		t.Fatal("devel release inside the one-hour publication window was treated as newer")
	}
	devel.PublishedAt = currentPublished.Add(2 * time.Hour)
	if !newerWithMetadata(devel, &current, "1.2.3", currentPublished.Add(-48*time.Hour).Unix(), "devel") {
		t.Fatal("devel release more than one hour newer than running release metadata was rejected")
	}
}

func TestInstallVerifiesChecksumBeforeReplacing(t *testing.T) {
	binaryName := BinaryName("countries", "")
	binary := []byte("replacement binary")
	digest := sha256.Sum256(binary)
	checksum := hex.EncodeToString(digest[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sha256.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", checksum, binaryName)
		case "/sha256-bad.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", strings.Repeat("0", 64), binaryName)
		case "/binary":
			_, _ = w.Write(binary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	release := &Release{TagName: "v2.0.0", Assets: []Asset{
		{Name: "sha256.txt", URL: server.URL + "/sha256.txt"},
		{Name: binaryName, URL: server.URL + "/binary"},
	}}
	currentPath := filepath.Join(testutil.TempDir(t), binaryName)
	if err := os.WriteFile(currentPath, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Install(context.Background(), server.Client(), release, binaryName, "countries", currentPath); err != nil {
		t.Fatalf("Install() error = %v", err)
	}
	updated, err := os.ReadFile(currentPath)
	if err != nil || string(updated) != string(binary) {
		t.Fatalf("installed binary = %q, err = %v", updated, err)
	}

	badRelease := &Release{TagName: "v3.0.0", Assets: []Asset{
		{Name: "sha256.txt", URL: server.URL + "/sha256-bad.txt"},
		{Name: binaryName, URL: server.URL + "/binary"},
	}}
	if err := Install(context.Background(), server.Client(), badRelease, binaryName, "countries", currentPath); err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("Install() error = %v, want checksum mismatch", err)
	}
	unchanged, err := os.ReadFile(currentPath)
	if err != nil || string(unchanged) != string(binary) {
		t.Fatalf("binary after checksum failure = %q, err = %v", unchanged, err)
	}
}

func TestStageAndApplyVerifiesChecksumAndVersion(t *testing.T) {
	binaryName := BinaryName("countries", "")
	binary := []byte("staged replacement binary")
	digest := sha256.Sum256(binary)
	checksum := hex.EncodeToString(digest[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sha256.txt":
			_, _ = fmt.Fprintf(w, "%s  %s\n", checksum, binaryName)
		case "/binary":
			_, _ = w.Write(binary)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	release := &Release{TagName: "v2.0.0", Assets: []Asset{
		{Name: "sha256.txt", URL: server.URL + "/sha256.txt"},
		{Name: binaryName, URL: server.URL + "/binary"},
	}}
	dataDir := filepath.Join(testutil.TempDir(t), "data")
	if err := Stage(context.Background(), server.Client(), release, binaryName, "countries", dataDir); err != nil {
		t.Fatalf("Stage() error = %v", err)
	}
	updateDir := filepath.Join(dataDir, "update")
	for name, want := range map[string]string{stagedBinaryName: string(binary), stagedHashName: checksum + "\n", stagedVersion: "v2.0.0\n", stagedPublished: "0001-01-01T00:00:00Z\n"} {
		path := filepath.Join(updateDir, name)
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("staged %s = %q, error = %v, want %q", name, got, err, want)
		}
	}
	if !CanApplyStaged() {
		return
	}
	currentPath := filepath.Join(testutil.TempDir(t), binaryName)
	if err := os.WriteFile(currentPath, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if applied, err := ApplyStaged(dataDir, currentPath, "v1.0.0", 0); err != nil || !applied {
		t.Fatalf("ApplyStaged() = (%t, %v), want applied", applied, err)
	}
	updated, err := os.ReadFile(currentPath)
	if err != nil || string(updated) != string(binary) {
		t.Fatalf("installed staged binary = %q, error = %v", updated, err)
	}
	for _, name := range []string{stagedBinaryName, stagedHashName, stagedVersion, stagedPublished} {
		if _, err := os.Stat(filepath.Join(updateDir, name)); !os.IsNotExist(err) {
			t.Fatalf("staged update artifact %s remains after apply: %v", name, err)
		}
	}
	if _, err := os.Stat(filepath.Join(updateDir, "v2.0.0.attempt")); !os.IsNotExist(err) {
		t.Fatalf("staged apply left an unnecessary update attempt marker: %v", err)
	}
}

func TestOpenStagedFileRejectsSymlinksAndWrongOwner(t *testing.T) {
	dir := testutil.TempDir(t)
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "countries.new.version")
	if err := os.WriteFile(target, []byte("v2.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, err := openStagedFile(link, -1); err == nil {
		t.Fatal("openStagedFile() accepted a symlink")
	}
	if _, err := openStagedFile(target, 2147483647); err == nil {
		t.Fatal("openStagedFile() accepted a file with the wrong owner")
	}
}

func TestManualUpdateTargetRequiresEffectiveOwner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows ownership is validated against the current account SID")
	}
	dir := testutil.TempDir(t)
	path := filepath.Join(dir, "countries")
	if err := os.WriteFile(path, []byte("current"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := validateManualInstallTarget(path, os.Geteuid()+1); err == nil {
		t.Fatal("manual update target accepted a different owner")
	}
}

func TestReadinessWatchdogMarkerValidationFailsClosed(t *testing.T) {
	root := t.TempDir()
	valid := filepath.Join(root, "ready")
	if err := os.WriteFile(valid, []byte("v2.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !hasValidReadinessMarker(valid, "v2.0.0") {
		t.Fatal("hasValidReadinessMarker() rejected the matching regular marker")
	}
	if hasValidReadinessMarker(valid, "v3.0.0") {
		t.Fatal("hasValidReadinessMarker() accepted a mismatched version")
	}
	blockedParent := filepath.Join(root, "file")
	if err := os.WriteFile(blockedParent, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hasValidReadinessMarker(filepath.Join(blockedParent, "v2.0.0.ready"), "v2.0.0") {
		t.Fatal("hasValidReadinessMarker() accepted a path whose lookup failed")
	}
}

func TestPendingUpdateRollsBackWhenReadyMarkerDoesNotMatch(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	previousPath := currentPath + ".previous"
	if err := os.WriteFile(previousPath, []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", Attempt: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(updateDir, "v2.0.0.ready"), []byte("v3.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, rolledBack, _, err := RecoverPendingUpdate(dataDir, currentPath, "v2.0.0", -1, -1, nil)
	if err != nil || !rolledBack {
		t.Fatalf("RecoverPendingUpdate() = (rolledBack=%t, err=%v), want rollback", rolledBack, err)
	}
	content, err := os.ReadFile(currentPath)
	if err != nil || string(content) != "previous" {
		t.Fatalf("restored binary = %q, err = %v", content, err)
	}
	rollback, markerPath, err := ReadRollbackMarker(dataDir, -1)
	if err != nil || rollback == nil || rollback.PreviousVersion != "v1.0.0" || rollback.AttemptedVersion != "v2.0.0" || markerPath == "" {
		t.Fatalf("ReadRollbackMarker() = (%+v, %q, %v), want rollback metadata", rollback, markerPath, err)
	}
}

func TestPendingUpdateWithPreviousVersionStillRecordsRollback(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "update"), 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(currentPath+".previous", []byte("previous backup"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	var events []string
	_, rolledBack, previousVersion, err := RecoverPendingUpdate(dataDir, currentPath, "v1.0.0", -1, -1, func(event, _ string, _ map[string]any) {
		events = append(events, event)
	})
	if err != nil || !rolledBack || previousVersion != "v1.0.0" {
		t.Fatalf("RecoverPendingUpdate() = (rolledBack=%t, previous=%q, err=%v), want rollback", rolledBack, previousVersion, err)
	}
	if len(events) != 2 || events[0] != "update.rollback_started" || events[1] != "update.rolled_back" {
		t.Fatalf("rollback events = %#v, want start and complete", events)
	}
	rollback, _, err := ReadRollbackMarker(dataDir, -1)
	if err != nil || rollback == nil || rollback.PreviousVersion != "v1.0.0" || rollback.AttemptedVersion != "v2.0.0" {
		t.Fatalf("ReadRollbackMarker() = (%+v, %v), want rollback metadata", rollback, err)
	}
}

func TestPendingUpdateAttemptRequiresMatchingEnvironmentAndRecord(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePendingUpdate(currentPath, "v1.0.0", "v2.0.0"); err != nil {
		t.Fatal(err)
	}
	t.Setenv(updateAttemptEnv, "v2.0.0")
	if matched, previous, err := PendingUpdateAttempt(dataDir, currentPath, "v2.0.0", -1); err != nil || !matched || previous != "v1.0.0" {
		t.Fatalf("PendingUpdateAttempt() = (%t, %q, %v), want (true, v1.0.0, nil)", matched, previous, err)
	}
	if matched, _, err := PendingUpdateAttempt(dataDir, currentPath, "v3.0.0", -1); err != nil || matched {
		t.Fatalf("PendingUpdateAttempt() with another version = (%t, %v), want false, nil", matched, err)
	}
}

func TestPendingUpdateReportsRollbackFailureStage(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", Attempt: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	var auditDetails map[string]any
	_, rolledBack, _, err := RecoverPendingUpdate(dataDir, currentPath, "v2.0.0", -1, -1, func(event, _ string, details map[string]any) {
		if event == "update.rollback_failed" {
			auditDetails = details
		}
	})
	if err == nil || rolledBack {
		t.Fatalf("RecoverPendingUpdate() = (rolledBack=%t, err=%v), want a rollback failure", rolledBack, err)
	}
	if auditDetails == nil || auditDetails["failure_stage"] != "rollback" {
		t.Fatalf("rollback audit details = %#v, want failure_stage rollback", auditDetails)
	}
	rollback, _, markerErr := ReadRollbackMarker(dataDir, -1)
	if markerErr != nil || rollback == nil || rollback.FailureStage != "rollback" {
		t.Fatalf("ReadRollbackMarker() = (%+v, %v), want rollback failure stage", rollback, markerErr)
	}
}

func TestPendingUpdatePreservesServiceFailureStage(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(currentPath+".previous", []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", Attempt: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	_, rolledBack, _, err := RecoverPendingUpdateAfterFailure(dataDir, currentPath, "v2.0.0", -1, -1, "", "service_restart", "service restart failed", nil)
	if err != nil || !rolledBack {
		t.Fatalf("RecoverPendingUpdateAfterFailure() = (rolledBack=%t, err=%v), want rollback", rolledBack, err)
	}
	rollback, _, err := ReadRollbackMarker(dataDir, -1)
	if err != nil || rollback == nil || rollback.FailureStage != "service_restart" || rollback.Reason != "service restart failed" {
		t.Fatalf("ReadRollbackMarker() = (%+v, %v), want service restart failure details", rollback, err)
	}
}

func TestPendingUpdateRecordsServiceStopFailureWithoutDeletingRecoveryState(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	if err := os.MkdirAll(filepath.Join(dataDir, "update"), 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(currentPath+".previous", []byte("previous"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", Attempt: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	if err := RecordUpdateRollbackFailure(dataDir, currentPath, -1, -1, "", "service_stop", "service could not be stopped", nil); err != nil {
		t.Fatalf("RecordUpdateRollbackFailure() error = %v", err)
	}
	for _, path := range []string{currentPath + ".previous", currentPath + ".update-pending.json"} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("recovery state %s was not preserved: %v", path, err)
		}
	}
	rollback, _, err := ReadRollbackMarker(dataDir, -1)
	if err != nil || rollback == nil || rollback.FailureStage != "service_stop" {
		t.Fatalf("ReadRollbackMarker() = (%+v, %v), want service_stop failure", rollback, err)
	}
}

func TestServiceAttemptHandoffConsumesMarkerExactlyOnce(t *testing.T) {
	dir := testutil.TempDir(t)
	dataDir := filepath.Join(dir, "data")
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	currentPath := filepath.Join(dir, "countries")
	if err := os.WriteFile(currentPath, []byte("candidate"), 0o755); err != nil {
		t.Fatal(err)
	}
	pending := pendingUpdate{PreviousVersion: "v1.0.0", AttemptedVersion: "v2.0.0", Attempt: "v2.0.0", InstallPath: currentPath}
	encoded, err := json.Marshal(pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateAtomic(currentPath+".update-pending.json", encoded); err != nil {
		t.Fatal(err)
	}
	attemptPath := filepath.Join(updateDir, "v2.0.0.attempt")
	if err := os.WriteFile(attemptPath, []byte("v2.0.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	attempt, previous, err := ConsumeServiceAttemptAs(dataDir, currentPath, "v2.0.0", -1, -1, "")
	if err != nil || !attempt {
		t.Fatalf("first ConsumeServiceAttemptAs() = (%t, %q, %v), want (true, v1.0.0, nil)", attempt, previous, err)
	}
	if _, err := os.Stat(attemptPath + ".consumed"); err != nil {
		t.Fatalf("consumed marker is missing: %v", err)
	}
	attempt, previous, err = ConsumeServiceAttemptAs(dataDir, currentPath, "v2.0.0", -1, -1, "")
	if err != nil || attempt {
		t.Fatalf("second ConsumeServiceAttemptAs() = (%t, %q, %v), want (false, empty, nil)", attempt, previous, err)
	}
}

func TestApplyStagedDiscardsInvalidChecksumAndOldVersion(t *testing.T) {
	if !CanApplyStaged() {
		t.Skip("staged updates are applied only by an elevated Unix process")
	}
	for _, test := range []struct {
		name    string
		version string
		hash    string
	}{
		{name: "old version", version: "v1.0.0", hash: strings.Repeat("0", sha256.Size*2)},
		{name: "bad checksum", version: "v2.0.0", hash: strings.Repeat("0", sha256.Size*2)},
	} {
		t.Run(test.name, func(t *testing.T) {
			dataDir := filepath.Join(testutil.TempDir(t), "data")
			updateDir := filepath.Join(dataDir, "update")
			if err := os.MkdirAll(updateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(updateDir, stagedBinaryName), []byte("staged"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(updateDir, stagedHashName), []byte(test.hash), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(updateDir, stagedVersion), []byte(test.version), 0o600); err != nil {
				t.Fatal(err)
			}
			currentPath := filepath.Join(testutil.TempDir(t), "countries")
			if err := os.WriteFile(currentPath, []byte("old binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			if applied, err := ApplyStaged(dataDir, currentPath, "v1.0.0", 0); err == nil || applied {
				t.Fatalf("ApplyStaged() = (%t, %v), want discarded error", applied, err)
			}
			for _, name := range []string{stagedBinaryName, stagedHashName, stagedVersion, stagedPublished} {
				if _, err := os.Stat(filepath.Join(updateDir, name)); !os.IsNotExist(err) {
					t.Fatalf("invalid staged artifact %s was not discarded: %v", name, err)
				}
			}
			current, err := os.ReadFile(currentPath)
			if err != nil || string(current) != "old binary" {
				t.Fatalf("installed binary changed after rejected update: %q, %v", current, err)
			}
		})
	}
}

func TestApplyStagedDiscardsCrashLeftoversWithoutVersionSelector(t *testing.T) {
	if !CanApplyStaged() {
		t.Skip("staged updates are applied only by an elevated Unix process")
	}
	dataDir := filepath.Join(testutil.TempDir(t), "data")
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string][]byte{
		stagedBinaryName: []byte("partial staged binary"),
		stagedHashName:   []byte(strings.Repeat("0", sha256.Size*2)),
	} {
		if err := os.WriteFile(filepath.Join(updateDir, name), contents, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	currentPath := filepath.Join(testutil.TempDir(t), "countries")
	if err := os.WriteFile(currentPath, []byte("old binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	if applied, err := ApplyStaged(dataDir, currentPath, "v1.0.0", 0); err == nil || applied {
		t.Fatalf("ApplyStaged() = (%t, %v), want incomplete-stage rejection", applied, err)
	}
	for _, name := range []string{stagedBinaryName, stagedHashName, stagedVersion, stagedPublished} {
		if _, err := os.Lstat(filepath.Join(updateDir, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crash-leftover artifact %s remains: %v", name, err)
		}
	}
}

func TestApplyStagedUsesBuildEpochForRollingRelease(t *testing.T) {
	if !CanApplyStaged() {
		t.Skip("staged updates are applied only by an elevated Unix process")
	}
	for _, test := range []struct {
		name         string
		publishedAt  time.Time
		buildEpoch   int64
		wantRejected bool
	}{{"newer", time.Unix(200, 0).UTC(), 100, false}, {"same build", time.Unix(100, 0).UTC(), 100, true}, {"missing timestamp", time.Time{}, 0, true}} {
		t.Run(test.name, func(t *testing.T) {
			dataDir := filepath.Join(testutil.TempDir(t), "data")
			updateDir := filepath.Join(dataDir, "update")
			if err := os.MkdirAll(updateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			binary := []byte("devel binary")
			checksum := sha256.Sum256(binary)
			if err := os.WriteFile(filepath.Join(updateDir, stagedBinaryName), binary, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(updateDir, stagedHashName), []byte(hex.EncodeToString(checksum[:])), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(updateDir, stagedVersion), []byte("devel"), 0o600); err != nil {
				t.Fatal(err)
			}
			if !test.publishedAt.IsZero() {
				if err := os.WriteFile(filepath.Join(updateDir, stagedPublished), []byte(test.publishedAt.Format(time.RFC3339Nano)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			currentPath := filepath.Join(testutil.TempDir(t), "countries")
			if err := os.WriteFile(currentPath, []byte("old binary"), 0o755); err != nil {
				t.Fatal(err)
			}
			applied, err := ApplyStaged(dataDir, currentPath, "devel", test.buildEpoch)
			if test.wantRejected {
				if err == nil || applied {
					t.Fatalf("ApplyStaged() = (%t, %v), want rejection", applied, err)
				}
				return
			}
			if err != nil || !applied {
				t.Fatalf("ApplyStaged() = (%t, %v), want applied", applied, err)
			}
		})
	}
}

func TestNormalizeBranchAliases(t *testing.T) {
	for alias, want := range map[string]string{"daily": "devel", "rolling": "devel", "dev": "devel", "development": "devel", "beta": "beta", "stable": "stable"} {
		if got := normalizeBranch(alias); got != want {
			t.Errorf("normalizeBranch(%q) = %q, want %q", alias, got, want)
		}
	}
}

func TestCompareVersionsHonorsPrereleaseOrdering(t *testing.T) {
	if got := compareVersions("v1.2.3-beta", "1.2.3"); got >= 0 {
		t.Errorf("beta compared as %d against stable release, want less than zero", got)
	}
	if got := compareVersions("v1.2.4", "1.2.3"); got <= 0 {
		t.Errorf("newer stable compared as %d, want greater than zero", got)
	}
}
