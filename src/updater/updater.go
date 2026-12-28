// Package updater checks release metadata and verifies binary update assets.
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
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/apimgr/countries/src/paths"
)

const (
	maxReleaseResponse = 8 << 20
	maxUpdateBinary    = 256 << 20
)

// InstallError identifies the update installation step that failed without
// exposing filesystem paths or downloaded content as an operator reason.
type InstallError struct {
	Stage string
	Err   error
}

func (err *InstallError) Error() string {
	return fmt.Sprintf("update %s failed: %v", err.Stage, err.Err)
}

func (err *InstallError) Unwrap() error { return err.Err }

func installFailure(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &InstallError{Stage: stage, Err: err}
}

// RestartSelfForUpdate passes the internal one-shot marker only to the
// replacement process that was just installed.
func RestartSelfForUpdate(version string) error {
	if version == "" {
		return errors.New("update attempt version is empty")
	}
	previous, wasSet := os.LookupEnv(updateAttemptEnv)
	if err := os.Setenv(updateAttemptEnv, version); err != nil {
		return fmt.Errorf("set update attempt marker: %w", err)
	}
	if err := RestartSelf(); err != nil {
		var restoreErr error
		if wasSet {
			restoreErr = os.Setenv(updateAttemptEnv, previous)
		} else {
			restoreErr = os.Unsetenv(updateAttemptEnv)
		}
		return errors.Join(err, restoreErr)
	}
	return nil
}

type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

type Release struct {
	TagName     string    `json:"tag_name"`
	Prerelease  bool      `json:"prerelease"`
	Draft       bool      `json:"draft"`
	PublishedAt time.Time `json:"published_at"`
	Assets      []Asset   `json:"assets"`
}

const (
	stagedBinaryName = "countries.new"
	stagedHashName   = "countries.sha256"
	stagedVersion    = "countries.new.version"
	stagedPublished  = "published_at"
)

func Check(ctx context.Context, client *http.Client, releasesURL, branch, currentVersion string, buildEpoch int64) (*Release, error) {
	return CheckWithDefer(ctx, client, releasesURL, branch, currentVersion, buildEpoch, 0, time.Now())
}

// CheckWithDefer selects the newest eligible release after applying the
// scheduled update deferral window. The devel channel intentionally ignores it.
func CheckWithDefer(ctx context.Context, client *http.Client, releasesURL, branch, currentVersion string, buildEpoch int64, deferDays int, now time.Time) (*Release, error) {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	branch = normalizeBranch(branch)
	if deferDays < 0 {
		deferDays = 0
	}
	if branch == "devel" {
		deferDays = 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, releasesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("create release request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "countries-updater")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("query releases: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("release query returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseResponse+1))
	if err != nil {
		return nil, fmt.Errorf("read release response: %w", err)
	}
	if len(body) > maxReleaseResponse {
		return nil, errors.New("release response exceeds size limit")
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return nil, fmt.Errorf("decode release response: %w", err)
	}
	cutoff := now.UTC().Add(-time.Duration(deferDays) * 24 * time.Hour)
	var candidates []*Release
	for index := range releases {
		release := &releases[index]
		if release.Draft || !eligible(release, branch) || (deferDays > 0 && (release.PublishedAt.IsZero() || release.PublishedAt.After(cutoff))) {
			continue
		}
		if !newerWithMetadata(release, &releases, currentVersion, buildEpoch, branch) {
			continue
		}
		candidates = append(candidates, release)
	}
	return selectRelease(candidates, branch), nil
}

// ReleaseChecksum fetches the checksum for one exact release tag from release
// metadata and its sha256.txt asset. It is intended for the privileged staged
// update phase, which must not trust checksum metadata writable by the service
// user.
func ReleaseChecksum(ctx context.Context, client *http.Client, releasesURL, tag, binaryName string) (string, error) {
	endpoint, err := url.Parse(releasesURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return "", errors.New("release metadata URL must be an absolute HTTPS URL")
	}
	if strings.TrimSpace(tag) == "" || strings.ContainsAny(tag, "\\/\x00\r\n") {
		return "", errors.New("release tag is invalid")
	}
	if strings.TrimSpace(binaryName) == "" || strings.ContainsAny(binaryName, "\\/\x00\r\n") {
		return "", errors.New("release binary name is invalid")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return "", fmt.Errorf("create release metadata request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "countries-updater")
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("fetch release metadata: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release metadata returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseResponse+1))
	if err != nil {
		return "", fmt.Errorf("read release metadata: %w", err)
	}
	if len(body) > maxReleaseResponse {
		return "", errors.New("release metadata exceeds size limit")
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return "", fmt.Errorf("decode release metadata: %w", err)
	}
	for _, release := range releases {
		if release.TagName != tag || release.Draft {
			continue
		}
		for _, asset := range release.Assets {
			if asset.Name != "sha256.txt" {
				continue
			}
			assetURL, err := url.Parse(asset.URL)
			if err != nil || assetURL.Scheme != "https" || assetURL.Host == "" || assetURL.User != nil {
				return "", errors.New("release checksum asset URL must be an absolute HTTPS URL")
			}
			return downloadChecksum(ctx, client, assetURL.String(), binaryName)
		}
		return "", fmt.Errorf("release %s has no sha256.txt asset", tag)
	}
	return "", fmt.Errorf("release %s was not found in official metadata", tag)
}

// ValidateStagedVersionOrdering checks a staged tag against fresh official release metadata.
func ValidateStagedVersionOrdering(ctx context.Context, client *http.Client, releasesURL, branch, tag, currentVersion string, buildEpoch int64) error {
	endpoint, err := url.Parse(releasesURL)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil {
		return errors.New("release metadata URL must be an absolute HTTPS URL")
	}
	if _, _, valid := releaseVersion(tag); !valid {
		return errors.New("staged release version is invalid")
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint.String(), nil)
	if err != nil {
		return fmt.Errorf("create release ordering request: %w", err)
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "countries-updater")
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("fetch release ordering metadata: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("release ordering metadata returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, maxReleaseResponse+1))
	if err != nil {
		return fmt.Errorf("read release ordering metadata: %w", err)
	}
	if len(body) > maxReleaseResponse {
		return errors.New("release ordering metadata exceeds size limit")
	}
	var releases []Release
	if err := json.Unmarshal(body, &releases); err != nil {
		return fmt.Errorf("decode release ordering metadata: %w", err)
	}
	branch = normalizeBranch(branch)
	for index := range releases {
		candidate := &releases[index]
		if candidate.TagName != tag || candidate.Draft {
			continue
		}
		if !eligible(candidate, branch) || !newerWithMetadata(candidate, &releases, currentVersion, buildEpoch, branch) {
			return errors.New("staged release is not newer than the running version on the active channel")
		}
		return nil
	}
	return errors.New("staged release was not found in official metadata")
}

func eligible(release *Release, branch string) bool {
	kind, _, valid := releaseVersion(release.TagName)
	if !valid {
		return false
	}
	switch branch {
	case "stable":
		return kind == releaseStable && !release.Prerelease
	case "beta":
		return kind == releaseStable && !release.Prerelease || kind == releaseBeta && release.Prerelease
	default:
		return kind == releaseStable && !release.Prerelease || (kind == releaseBeta || kind == releaseDevel) && release.Prerelease
	}
}

type releaseKind uint8

const (
	releaseInvalid releaseKind = iota
	releaseStable
	releaseBeta
	releaseDevel
)

func releaseVersion(tag string) (releaseKind, string, bool) {
	value := strings.TrimSpace(tag)
	if strings.EqualFold(value, "devel") {
		return releaseDevel, "devel", true
	}
	if len(value) > 0 && (value[0] == 'v' || value[0] == 'V') {
		value = value[1:]
	}
	if strings.HasSuffix(value, "-beta") {
		base := strings.TrimSuffix(value, "-beta")
		if len(base) == 14 {
			if _, err := time.Parse("20060102150405", base); err == nil {
				return releaseBeta, "timestamp:" + base, true
			}
		}
		if parts, ok := semanticVersionParts(base); ok {
			return releaseBeta, "semver:" + strings.Join(parts, "."), true
		}
		return releaseInvalid, "", false
	}
	if parts, ok := semanticVersionParts(value); ok {
		return releaseStable, "semver:" + strings.Join(parts, "."), true
	}
	return releaseInvalid, "", false
}

func semanticVersionParts(value string) ([]string, bool) {
	segments := strings.Split(value, ".")
	if len(segments) != 3 {
		return nil, false
	}
	for _, segment := range segments {
		if segment == "" {
			return nil, false
		}
		if len(segment) > 1 && segment[0] == '0' {
			return nil, false
		}
		for _, digit := range segment {
			if digit < '0' || digit > '9' {
				return nil, false
			}
		}
	}
	return segments, true
}

func compareSemVer(left, right string) int {
	leftParts, leftOK := semanticVersionParts(left)
	rightParts, rightOK := semanticVersionParts(right)
	if !leftOK || !rightOK {
		return 0
	}
	for index := range leftParts {
		if len(leftParts[index]) > len(rightParts[index]) || len(leftParts[index]) == len(rightParts[index]) && leftParts[index] > rightParts[index] {
			return 1
		}
		if len(leftParts[index]) < len(rightParts[index]) || len(leftParts[index]) == len(rightParts[index]) && leftParts[index] < rightParts[index] {
			return -1
		}
	}
	return 0
}

func compareVersions(left, right string) int {
	leftKind, leftValue, leftOK := releaseVersion(left)
	rightKind, rightValue, rightOK := releaseVersion(right)
	if !leftOK || !rightOK {
		return 0
	}
	if leftKind == releaseStable && rightKind == releaseBeta {
		format, base, _ := strings.Cut(rightValue, ":")
		if format != "semver" {
			return 0
		}
		if comparison := compareSemVer(strings.TrimPrefix(leftValue, "semver:"), base); comparison != 0 {
			return comparison
		}
		return 1
	}
	if leftKind == releaseBeta && rightKind == releaseStable {
		format, base, _ := strings.Cut(leftValue, ":")
		if format != "semver" {
			return 0
		}
		if comparison := compareSemVer(base, strings.TrimPrefix(rightValue, "semver:")); comparison != 0 {
			return comparison
		}
		return -1
	}
	if leftKind != rightKind {
		return 0
	}
	switch leftKind {
	case releaseStable:
		return compareSemVer(strings.TrimPrefix(leftValue, "semver:"), strings.TrimPrefix(rightValue, "semver:"))
	case releaseBeta:
		leftFormat, leftBase, _ := strings.Cut(leftValue, ":")
		rightFormat, rightBase, _ := strings.Cut(rightValue, ":")
		if leftFormat != rightFormat {
			return 0
		}
		if leftFormat == "timestamp" {
			return strings.Compare(leftBase, rightBase)
		}
		return compareSemVer(leftBase, rightBase)
	default:
		return 0
	}
}

func newerWithMetadata(candidate *Release, releases *[]Release, currentVersion string, buildEpoch int64, branch string) bool {
	candidateKind, _, candidateValid := releaseVersion(candidate.TagName)
	if !candidateValid {
		return false
	}
	if candidateKind == releaseDevel {
		reference := time.Time{}
		if releases != nil {
			for index := range *releases {
				current := &(*releases)[index]
				if strings.EqualFold(releaseTagKey(current.TagName), releaseTagKey(currentVersion)) && !current.PublishedAt.IsZero() {
					reference = current.PublishedAt
					break
				}
			}
		}
		if reference.IsZero() && buildEpoch > 0 {
			reference = time.Unix(buildEpoch, 0).UTC()
		}
		return !reference.IsZero() && !candidate.PublishedAt.IsZero() && candidate.PublishedAt.After(reference.Add(time.Hour))
	}
	currentKind, _, currentValid := releaseVersion(currentVersion)
	if currentValid && candidateKind == currentKind {
		comparison := compareVersions(candidate.TagName, currentVersion)
		if comparison != 0 {
			return comparison > 0
		}
		return false
	}
	if releases != nil {
		for index := range *releases {
			current := &(*releases)[index]
			if strings.EqualFold(releaseTagKey(current.TagName), releaseTagKey(currentVersion)) && !current.PublishedAt.IsZero() {
				return candidate.PublishedAt.After(current.PublishedAt)
			}
		}
	}
	if buildEpoch <= 0 || candidate.PublishedAt.IsZero() {
		return false
	}
	return candidate.PublishedAt.After(time.Unix(buildEpoch, 0).UTC())
}

func releaseTagKey(tag string) string {
	value := strings.TrimSpace(tag)
	if len(value) > 0 && (value[0] == 'v' || value[0] == 'V') {
		value = value[1:]
	}
	return value
}

func selectRelease(candidates []*Release, branch string) *Release {
	if len(candidates) == 0 {
		return nil
	}
	if branch == "stable" {
		var best *Release
		for _, candidate := range candidates {
			if best == nil || compareVersions(candidate.TagName, best.TagName) > 0 {
				best = candidate
			}
		}
		return best
	}
	if branch == "beta" {
		var bestStable, bestBeta *Release
		for _, candidate := range candidates {
			kind, _, _ := releaseVersion(candidate.TagName)
			if kind == releaseStable && (bestStable == nil || compareVersions(candidate.TagName, bestStable.TagName) > 0) {
				bestStable = candidate
			}
			if kind == releaseBeta && (bestBeta == nil || betaCandidateNewer(candidate, bestBeta)) {
				bestBeta = candidate
			}
		}
		if bestStable == nil {
			return bestBeta
		}
		if bestBeta == nil || !bestBeta.PublishedAt.After(bestStable.PublishedAt) {
			return bestStable
		}
		return bestBeta
	}
	var best *Release
	for _, candidate := range candidates {
		if best == nil || candidate.PublishedAt.After(best.PublishedAt) {
			best = candidate
		}
	}
	return best
}

func betaCandidateNewer(left, right *Release) bool {
	comparison := compareVersions(left.TagName, right.TagName)
	leftKind, _, _ := releaseVersion(left.TagName)
	rightKind, _, _ := releaseVersion(right.TagName)
	if leftKind == rightKind && comparison != 0 {
		return comparison > 0
	}
	return left.PublishedAt.After(right.PublishedAt)
}

func normalizeBranch(branch string) string {
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "beta":
		return "beta"
	case "devel", "daily", "rolling", "dev", "development":
		return "devel"
	default:
		return "stable"
	}
}

func BinaryName(projectName, suffix string) string {
	name := fmt.Sprintf("%s-%s-%s", projectName, runtime.GOOS, runtime.GOARCH)
	if suffix != "" {
		name = projectName + "-cli-" + runtime.GOOS + "-" + runtime.GOARCH
	}
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return name
}

func Install(ctx context.Context, client *http.Client, release *Release, binaryName, internalName, currentPath string) error {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	tempDir, err := paths.CreateTempDir(internalName)
	if err != nil {
		return fmt.Errorf("create updater workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	newBinary, _, err := downloadVerifiedBinary(ctx, client, release, binaryName, tempDir)
	if err != nil {
		return err
	}
	return replaceBinary(currentPath, newBinary)
}

// InstallPending verifies an explicit update and installs it with the same
// pending-readiness lifecycle used by staged updates.
func InstallPending(ctx context.Context, client *http.Client, release *Release, binaryName, internalName, serviceName, dataDir, currentPath, currentVersion string, expectedUID int) error {
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return installFailure("resolve_path", err)
	}
	if err := validateManualInstallTarget(resolvedPath, expectedUID); err != nil {
		return installFailure("install_target", err)
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	tempDir, err := paths.CreateTempDir(internalName)
	if err != nil {
		return installFailure("workspace", fmt.Errorf("create updater workspace: %w", err))
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	newBinary, _, err := downloadVerifiedBinary(ctx, client, release, binaryName, tempDir)
	if err != nil {
		return installFailure("download_verify", err)
	}
	if err := removeUpdateMarker(filepath.Join(dataDir, "update", release.TagName+".ready")); err != nil {
		return installFailure("clear_readiness_marker", fmt.Errorf("clear stale update readiness marker: %w", err))
	}
	pending, err := preparePendingUpdate(resolvedPath, currentVersion, release.TagName)
	if err != nil {
		return installFailure("preserve_previous", err)
	}
	if err := replaceBinary(resolvedPath, newBinary); err != nil {
		return installFailure("replace_binary", err)
	}
	if runtime.GOOS == "windows" {
		if err := writeAttemptMarker(dataDir, pending.AttemptedVersion, expectedUID, serviceName); err != nil {
			rollbackErr := rollbackPendingUpdate(dataDir, resolvedPath, pending)
			return errors.Join(installFailure("attempt_marker", fmt.Errorf("write update attempt marker: %w", err)), rollbackErr)
		}
	}
	return nil
}

// WritePerUserUpdateAttempt creates the one-shot handoff used when a per-user
// Unix update has no service manager to supervise its readiness.
func WritePerUserUpdateAttempt(dataDir, version string, expectedUID int) error {
	return writeAttemptMarker(dataDir, version, expectedUID, "")
}

// Stage downloads a release into a private data directory without replacing
// the running binary.
func Stage(ctx context.Context, client *http.Client, release *Release, binaryName, internalName, dataDir string) error {
	if release == nil {
		return errors.New("release is unavailable")
	}
	if executable, err := os.Executable(); err != nil {
		return fmt.Errorf("resolve executable before staging update: %w", err)
	} else if pending, pendingErr := pendingUpdateExists(executable); pendingErr != nil {
		return pendingErr
	} else if pending {
		return errors.New("cannot stage an update while a previous update is pending")
	}
	if isRollingVersion(release.TagName) && release.PublishedAt.IsZero() {
		return errors.New("rolling release has no published timestamp")
	}
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Minute}
	}
	updateDir := filepath.Join(dataDir, "update")
	if err := os.MkdirAll(updateDir, 0o700); err != nil {
		return fmt.Errorf("create staged update directory: %w", err)
	}
	updateInfo, err := os.Lstat(updateDir)
	if err != nil || !updateInfo.IsDir() || updateInfo.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("staged update path is not a safe directory: %s", updateDir)
	}
	if err := os.Chmod(updateDir, 0o700); err != nil {
		return fmt.Errorf("secure staged update directory: %w", err)
	}
	if err := removeStagedArtifacts(updateDir); err != nil {
		return fmt.Errorf("remove previous staged update: %w", err)
	}
	tempDir, err := paths.CreateTempDir(internalName)
	if err != nil {
		return fmt.Errorf("create updater workspace: %w", err)
	}
	defer func() { _ = os.RemoveAll(tempDir) }()
	newBinary, checksum, err := downloadVerifiedBinary(ctx, client, release, binaryName, tempDir)
	if err != nil {
		return err
	}
	stagedBinary := filepath.Join(updateDir, stagedBinaryName)
	hashPath := filepath.Join(updateDir, stagedHashName)
	versionPath := filepath.Join(updateDir, stagedVersion)
	binaryTemp, err := os.CreateTemp(updateDir, ".countries.new-*")
	if err != nil {
		return fmt.Errorf("create staged binary: %w", err)
	}
	binaryTempPath := binaryTemp.Name()
	defer func() { _ = os.Remove(binaryTempPath) }()
	if err := binaryTemp.Chmod(0o700); err != nil {
		_ = binaryTemp.Close()
		return fmt.Errorf("set staged binary permissions: %w", err)
	}
	source, err := os.Open(newBinary)
	if err != nil {
		_ = binaryTemp.Close()
		return fmt.Errorf("open verified binary: %w", err)
	}
	_, copyErr := io.Copy(binaryTemp, source)
	sourceCloseErr := source.Close()
	syncErr := binaryTemp.Sync()
	closeErr := binaryTemp.Close()
	if copyErr != nil {
		return fmt.Errorf("write staged binary: %w", copyErr)
	}
	if sourceCloseErr != nil {
		return fmt.Errorf("close verified binary: %w", sourceCloseErr)
	}
	if syncErr != nil {
		return fmt.Errorf("sync staged binary: %w", syncErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close staged binary: %w", closeErr)
	}
	if err := os.Rename(binaryTempPath, stagedBinary); err != nil {
		return fmt.Errorf("install staged binary: %w", err)
	}
	if err := writePrivateAtomic(hashPath, []byte(checksum+"\n")); err != nil {
		_ = os.Remove(stagedBinary)
		return fmt.Errorf("write staged checksum: %w", err)
	}
	if err := writePrivateAtomic(versionPath, []byte(release.TagName+"\n")); err != nil {
		_ = os.Remove(stagedBinary)
		_ = os.Remove(hashPath)
		return fmt.Errorf("write staged version: %w", err)
	}
	if err := writePrivateAtomic(filepath.Join(updateDir, stagedPublished), []byte(release.PublishedAt.UTC().Format(time.RFC3339Nano)+"\n")); err != nil {
		_ = os.Remove(stagedBinary)
		_ = os.Remove(hashPath)
		_ = os.Remove(versionPath)
		return fmt.Errorf("write staged release timestamp: %w", err)
	}
	return nil
}

func pendingUpdateExists(currentPath string) (bool, error) {
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return false, fmt.Errorf("resolve installed executable before staging update: %w", err)
	}
	_, err = os.Lstat(resolvedPath + ".update-pending.json")
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect pending update before staging: %w", err)
	}
	return true, nil
}

// ApplyStaged validates and installs a staged update when the process has
// permission to replace the installed binary.
func ApplyStaged(dataDir, currentPath, currentVersion string, currentBuildEpoch int64) (bool, error) {
	return applyStaged(dataDir, currentPath, currentVersion, currentBuildEpoch, "", -1)
}

// ApplyStagedVerified applies a staged update only after validating its binary
// against a checksum fetched from trusted release metadata by the caller.
func ApplyStagedVerified(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string) (bool, error) {
	return ApplyStagedVerifiedAs(dataDir, currentPath, currentVersion, currentBuildEpoch, trustedChecksum, -1)
}

// ApplyStagedVerifiedAs requires staged metadata and binary to be owned by expectedUID.
func ApplyStagedVerifiedAs(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string, expectedUID int) (bool, error) {
	return applyStagedVerifiedAs(dataDir, currentPath, currentVersion, currentBuildEpoch, trustedChecksum, expectedUID, false)
}

// ApplyStagedVerifiedOrderedAs applies a staged update after checksum and release-order validation against official metadata.
func ApplyStagedVerifiedOrderedAs(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string, expectedUID int) (bool, error) {
	return applyStagedVerifiedAs(dataDir, currentPath, currentVersion, currentBuildEpoch, trustedChecksum, expectedUID, true)
}

func applyStagedVerifiedAs(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string, expectedUID int, orderingVerified bool) (bool, error) {
	if len(trustedChecksum) != sha256.Size*2 {
		return false, discardStaged(filepath.Join(dataDir, "update"), errors.New("trusted staged update checksum is invalid"))
	}
	if _, err := hex.DecodeString(trustedChecksum); err != nil {
		return false, discardStaged(filepath.Join(dataDir, "update"), errors.New("trusted staged update checksum is invalid"))
	}
	return applyStagedWithOrdering(dataDir, currentPath, currentVersion, currentBuildEpoch, trustedChecksum, expectedUID, orderingVerified)
}

// DiscardStaged removes staged update artifacts after trusted metadata cannot
// be fetched or validated, preserving both the cause and any cleanup failure.
func DiscardStaged(dataDir string, cause error) error {
	if cause == nil {
		cause = errors.New("staged update was rejected")
	}
	return discardStaged(filepath.Join(dataDir, "update"), cause)
}

func applyStaged(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string, expectedUID int) (bool, error) {
	return applyStagedWithOrdering(dataDir, currentPath, currentVersion, currentBuildEpoch, trustedChecksum, expectedUID, false)
}

func applyStagedWithOrdering(dataDir, currentPath, currentVersion string, currentBuildEpoch int64, trustedChecksum string, expectedUID int, orderingVerified bool) (bool, error) {
	if !CanApplyStaged() {
		return false, nil
	}
	resolvedPath, err := resolveInstallPath(currentPath)
	if err != nil {
		return false, fmt.Errorf("resolve installed executable: %w", err)
	}
	currentPath = resolvedPath
	updateDir := filepath.Join(dataDir, "update")
	versionFile, err := openStagedFile(filepath.Join(updateDir, stagedVersion), expectedUID)
	if os.IsNotExist(err) {
		staged, inspectErr := stagedArtifactsExist(updateDir)
		if inspectErr != nil {
			return false, fmt.Errorf("inspect incomplete staged update: %w", inspectErr)
		}
		if staged {
			return false, discardStaged(updateDir, errors.New("incomplete staged update has no version selector"))
		}
		return false, nil
	}
	if err != nil {
		return false, discardStaged(updateDir, fmt.Errorf("read staged update version: %w", err))
	}
	versionBytes, readErr := io.ReadAll(io.LimitReader(versionFile, 65))
	closeErr := versionFile.Close()
	if readErr != nil || closeErr != nil || len(versionBytes) > 64 {
		versionErr := errors.Join(readErr, closeErr)
		if len(versionBytes) > 64 {
			versionErr = errors.Join(versionErr, errors.New("staged update version exceeds 64 bytes"))
		}
		return false, discardStaged(updateDir, versionErr)
	}
	metadataVersion := strings.TrimSpace(string(versionBytes))
	if metadataVersion == "" {
		return false, discardStaged(updateDir, errors.New("staged update metadata is invalid"))
	}
	checksum := trustedChecksum
	if checksum == "" {
		hashBytes, err := readStagedContents(filepath.Join(updateDir, stagedHashName), expectedUID, 256)
		if err != nil {
			return false, discardStaged(updateDir, fmt.Errorf("read staged update checksum: %w", err))
		}
		checksum = strings.TrimSpace(string(hashBytes))
		if len(checksum) != sha256.Size*2 {
			return false, discardStaged(updateDir, errors.New("staged update metadata is invalid"))
		}
	}
	if isRollingVersion(metadataVersion) {
		publishedBytes, publishedErr := readStagedContents(filepath.Join(updateDir, stagedPublished), expectedUID, 64)
		publishedAt, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(publishedBytes)))
		if publishedErr != nil || parseErr != nil || publishedAt.Unix() <= currentBuildEpoch {
			return false, discardStaged(updateDir, errors.New("staged rolling release is not newer than the running build"))
		}
	} else if !orderingVerified && compareVersions(metadataVersion, currentVersion) <= 0 {
		return false, discardStaged(updateDir, fmt.Errorf("staged version %q is not newer than %q", metadataVersion, currentVersion))
	}
	stagedBinary := filepath.Join(updateDir, stagedBinaryName)
	stagedFile, err := openStagedFile(stagedBinary, expectedUID)
	if err != nil {
		return false, discardStaged(updateDir, fmt.Errorf("open staged update binary: %w", err))
	}
	protected, err := os.CreateTemp(filepath.Dir(currentPath), ".countries-update-verified-*")
	if err != nil {
		_ = stagedFile.Close()
		return false, discardStaged(updateDir, fmt.Errorf("create protected update copy: %w", err))
	}
	protectedPath := protected.Name()
	defer func() { _ = os.Remove(protectedPath) }()
	if err := protected.Chmod(0o600); err != nil {
		_ = stagedFile.Close()
		_ = protected.Close()
		return false, discardStaged(updateDir, fmt.Errorf("secure protected update copy: %w", err))
	}
	_, copyErr := io.Copy(protected, stagedFile)
	stageCloseErr := stagedFile.Close()
	syncErr := protected.Sync()
	protectedCloseErr := protected.Close()
	if copyErr != nil || stageCloseErr != nil || syncErr != nil || protectedCloseErr != nil {
		return false, discardStaged(updateDir, errors.Join(copyErr, stageCloseErr, syncErr, protectedCloseErr))
	}
	if err := verifyChecksum(protectedPath, checksum); err != nil {
		return false, discardStaged(updateDir, err)
	}
	if err := removeUpdateMarker(filepath.Join(updateDir, metadataVersion+".ready")); err != nil {
		return false, discardStaged(updateDir, fmt.Errorf("clear stale update readiness marker: %w", err))
	}
	_, err = preparePendingUpdate(currentPath, currentVersion, metadataVersion)
	if err != nil {
		return false, discardStaged(updateDir, err)
	}
	if err := replaceBinary(currentPath, protectedPath); err != nil {
		return false, discardStaged(updateDir, err)
	}
	if err := removeStagedArtifacts(updateDir); err != nil {
		return false, fmt.Errorf("remove applied staged update: %w", err)
	}
	return true, nil
}

func stagedArtifactsExist(updateDir string) (bool, error) {
	for _, name := range []string{stagedBinaryName, stagedHashName, stagedPublished} {
		if _, err := os.Lstat(filepath.Join(updateDir, name)); err == nil {
			return true, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func isRollingVersion(version string) bool {
	return strings.EqualFold(strings.TrimSpace(version), "devel") || strings.EqualFold(strings.TrimSpace(version), "daily")
}

// StagedVersion returns the staged release identifier when one is present.
func StagedVersion(dataDir string) (string, error) {
	return StagedVersionAs(dataDir, -1)
}

// StagedVersionAs reads the bounded version selector only from a regular file
// owned by expectedUID.
func StagedVersionAs(dataDir string, expectedUID int) (string, error) {
	content, err := readStagedContents(filepath.Join(dataDir, "update", stagedVersion), expectedUID, 64)
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(string(content))
	if version == "" || len(version) > 128 || strings.ContainsAny(version, "\\/\x00\r\n") {
		return "", errors.New("staged version metadata is invalid")
	}
	return version, nil
}

func readStagedContents(path string, expectedUID, maximum int) ([]byte, error) {
	file, err := openStagedFile(path, expectedUID)
	if err != nil {
		return nil, err
	}
	content, readErr := io.ReadAll(io.LimitReader(file, int64(maximum+1)))
	closeErr := file.Close()
	if readErr != nil || closeErr != nil {
		return nil, errors.Join(readErr, closeErr)
	}
	if len(content) > maximum {
		return nil, fmt.Errorf("staged metadata exceeds %d bytes", maximum)
	}
	return content, nil
}

func openStagedFile(path string, expectedUID int) (*os.File, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("staged update entry is not a regular file")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		_ = file.Close()
		return nil, errors.New("staged update entry changed while opening")
	}
	if err := verifyStagedOwner(opened, expectedUID); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func removeStagedArtifacts(updateDir string) error {
	var failures []error
	for _, name := range []string{stagedBinaryName, stagedHashName, stagedVersion, stagedPublished} {
		if err := os.Remove(filepath.Join(updateDir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func writePrivateAtomic(path string, contents []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), ".staged-metadata-*")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(contents); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	return os.Rename(temporaryPath, path)
}

func discardStaged(updateDir string, cause error) error {
	if err := removeStagedArtifacts(updateDir); err != nil {
		return errors.Join(cause, fmt.Errorf("remove invalid staged update: %w", err))
	}
	return cause
}

func downloadVerifiedBinary(ctx context.Context, client *http.Client, release *Release, binaryName, tempDir string) (string, string, error) {
	if release == nil {
		return "", "", errors.New("release is unavailable")
	}
	var binaryAsset, checksumAsset *Asset
	for index := range release.Assets {
		asset := &release.Assets[index]
		if asset.Name == binaryName {
			binaryAsset = asset
		}
		if asset.Name == "sha256.txt" {
			checksumAsset = asset
		}
	}
	if binaryAsset == nil || checksumAsset == nil {
		return "", "", fmt.Errorf("release %s is missing %s or sha256.txt", release.TagName, binaryName)
	}
	checksum, err := downloadChecksum(ctx, client, checksumAsset.URL, binaryName)
	if err != nil {
		return "", "", err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, binaryAsset.URL, nil)
	if err != nil {
		return "", "", fmt.Errorf("create binary download request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return "", "", fmt.Errorf("download update binary: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("binary download returned HTTP %d", response.StatusCode)
	}
	newBinary := filepath.Join(tempDir, "update.tmp")
	file, err := os.OpenFile(newBinary, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		return "", "", fmt.Errorf("create update file: %w", err)
	}
	hash := sha256.New()
	written, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(response.Body, maxUpdateBinary+1))
	closeErr := file.Close()
	if copyErr != nil {
		return "", "", fmt.Errorf("save update binary: %w", copyErr)
	}
	if closeErr != nil {
		return "", "", fmt.Errorf("close update binary: %w", closeErr)
	}
	if written == 0 || written > maxUpdateBinary {
		return "", "", fmt.Errorf("update binary has invalid size %d", written)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); !strings.EqualFold(actual, checksum) {
		return "", "", fmt.Errorf("update checksum mismatch: expected %s, got %s", checksum, actual)
	}
	return newBinary, checksum, nil
}

func verifyChecksum(filePath, expectedHash string) error {
	if _, err := hex.DecodeString(expectedHash); err != nil {
		return errors.New("staged update checksum is invalid")
	}
	file, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("open staged update binary: %w", err)
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("inspect staged update binary: %w", err)
	}
	if info.Size() <= 0 || info.Size() > maxUpdateBinary {
		return fmt.Errorf("staged update binary has invalid size %d", info.Size())
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return fmt.Errorf("hash staged update binary: %w", err)
	}
	if actual := hex.EncodeToString(hash.Sum(nil)); !strings.EqualFold(actual, expectedHash) {
		return fmt.Errorf("staged update checksum mismatch: expected %s, got %s", expectedHash, actual)
	}
	return nil
}

func downloadChecksum(ctx context.Context, client *http.Client, url, binaryName string) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("create checksum request: %w", err)
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("download checksums: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("checksum download returned HTTP %d", response.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read checksums: %w", err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == binaryName && len(fields[0]) == sha256.Size*2 {
			if _, err := hex.DecodeString(fields[0]); err == nil {
				return fields[0], nil
			}
		}
	}
	return "", fmt.Errorf("sha256.txt has no checksum for %s", binaryName)
}
