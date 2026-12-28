#!/usr/bin/env bash
# @@License : WTFPL
set -euo pipefail

project_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
project_org="$(awk -F': *' '$1 == "project_org" { print $2; exit }' "$project_dir/IDEA.md")"
internal_name="$(awk -F': *' '$1 == "internal_name" { print $2; exit }' "$project_dir/IDEA.md")"
if [[ -z "$project_org" || -z "$internal_name" ]]; then
  printf 'IDEA.md must define project_org and internal_name for E2E artifacts.\n' >&2
  exit 1
fi
project_tmp_dir="${TMPDIR:-$HOME/.local/tmp}/${project_org}/${internal_name}"
artifact_parent="$project_tmp_dir/runs"
module_cache="$project_tmp_dir/go/mod"
build_cache="$project_tmp_dir/go/build"
mkdir -p "$artifact_parent" "$module_cache" "$build_cache"
artifact_dir="$(mktemp -d "$artifact_parent/${internal_name}-XXXXXX")"
chmod 700 "$artifact_dir"
network_name="countries-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
network_subnet=""
browser_name="countries-browser-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
server_name="countries-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
keep_artifacts=0

__cleanup() {
  local status=$?
  if docker container inspect "$browser_name" >/dev/null 2>&1; then
    docker stop --time 10 "$browser_name" >/dev/null 2>&1 || true
  fi
  docker network rm "$network_name" >/dev/null 2>&1 || true
  if [[ "$status" -eq 0 && "$keep_artifacts" -eq 0 ]]; then
    rm -r -- "$artifact_dir"
  else
    printf 'E2E artifacts preserved at %s\n' "$artifact_dir" >&2
  fi
}
trap __cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if ! command -v docker >/dev/null 2>&1; then
  printf 'Docker is required for the browser E2E suite.\n' >&2
  exit 1
fi
if ! docker image inspect casjaysdev/go:latest >/dev/null 2>&1; then
  printf 'Required Go container image casjaysdev/go:latest is not available locally.\n' >&2
  exit 1
fi
if ! docker image inspect chromedp/headless-shell:latest >/dev/null 2>&1; then
  printf 'Required browser image chromedp/headless-shell:latest is not available locally.\n' >&2
  exit 1
fi

port=""
for candidate in $(seq 64000 64999 | shuf); do
  if python3 -c 'import socket, sys; s=socket.socket(); s.bind(("", int(sys.argv[1]))); s.close()' "$candidate" 2>/dev/null; then
    port="$candidate"
    break
  fi
done
if [[ -z "$port" ]]; then
  printf 'No available port in the required 64000–64999 range.\n' >&2
  exit 1
fi
tmp_dir="$artifact_dir/tmp"
mkdir -p "$tmp_dir"
find "$module_cache" "$build_cache" -type d -exec chown 65534:65534 {} +
chown -R 65534:65534 "$artifact_dir"

download_name="countries-$(od -An -N4 -tx1 /dev/urandom | tr -d ' \n')"
timeout -k 30 3600 docker run --rm --no-healthcheck \
  --name "$download_name" \
  --memory=8g \
  --cpus=2 \
  --cpu-shares=256 \
  --entrypoint go \
  --user 65534:65534 \
  -v "$project_dir:/workspace:ro" \
  -v "$module_cache:/usr/local/share/go/pkg/mod" \
  -v "$build_cache:/usr/local/share/go/cache" \
  -v "$tmp_dir:/artifacts/tmp" \
  -w /workspace \
  -e GOCACHE=/usr/local/share/go/cache \
  -e TMPDIR=/artifacts/tmp \
  -e GOFLAGS=-buildvcs=false \
  -e CGO_ENABLED=0 \
  casjaysdev/go:latest mod download

for _ in {1..64}; do
  network_subnet="10.252.$((RANDOM % 256)).0/24"
  if docker network create --internal --subnet "$network_subnet" "$network_name" >/dev/null 2>&1; then
    break
  fi
  network_subnet=""
done
if [[ -z "$network_subnet" ]]; then
  printf 'Could not create an isolated browser network from the available private subnets.\n' >&2
  exit 1
fi
timeout -k 30 3600 docker run --rm -d --no-healthcheck \
  --network "$network_name" \
  --network-alias countries-e2e-browser \
  --name "$browser_name" \
  --memory=2g \
  --cpus=1 \
  --cpu-shares=256 \
  chromedp/headless-shell:latest \
  --unsafely-treat-insecure-origin-as-secure="http://countries-e2e-server:$port" >/dev/null

set +e
# The container shell must expand E2E_TEST_RUN after Docker starts.
# shellcheck disable=SC2016
timeout -k 30 7200 docker run --rm \
  --no-healthcheck \
  --name "$server_name" \
  --memory=8g \
  --cpus=2 \
  --cpu-shares=256 \
  --entrypoint sh \
  --network "$network_name" \
  --network-alias countries-e2e-server \
  --user 65534:65534 \
  -v "$project_dir:/workspace:ro" \
  -v "$artifact_dir:/artifacts" \
  -v "$module_cache:/usr/local/share/go/pkg/mod" \
  -v "$build_cache:/usr/local/share/go/cache" \
  -w /workspace \
  -e GOCACHE=/usr/local/share/go/cache \
  -e TMPDIR=/artifacts/tmp \
  -e GOFLAGS=-buildvcs=false \
  -e CGO_ENABLED=0 \
  -e COUNTRIES_E2E_TMPDIR=/artifacts \
  -e COUNTRIES_E2E_PORT="$port" \
  -e COUNTRIES_E2E_BASE_URL="http://countries-e2e-server:$port" \
  -e COUNTRIES_E2E_BINARY=/artifacts/countries \
  -e CHROMEDP_REMOTE_WS=ws://countries-e2e-browser:9222/ \
  -e E2E_TEST_RUN="${E2E_TEST_RUN:-.}" \
  casjaysdev/go:latest \
  -c 'go build -tags e2e -trimpath -o /artifacts/countries ./src && go test -timeout 95m -tags e2e -run "$E2E_TEST_RUN" ./tests/e2e/...'
status=$?
set -e
if [[ "$status" -ne 0 ]]; then
  keep_artifacts=1
  exit "$status"
fi
