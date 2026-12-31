#!/usr/bin/env bash

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
PROJECT_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
cd "${PROJECT_DIR}"

PROJECT_ORG="$(awk -F ': *' '$1 == "project_org" { print $2; exit }' IDEA.md)"
INTERNAL_NAME="$(awk -F ': *' '$1 == "internal_name" { print $2; exit }' IDEA.md)"
if [[ ! "${PROJECT_ORG}" =~ ^[A-Za-z0-9._-]+$ || ! "${INTERNAL_NAME}" =~ ^[A-Za-z0-9._-]+$ ]]; then
	echo "ERROR: IDEA.md must define safe project_org and internal_name values." >&2
	exit 1
fi

TMP_ROOT="${TMPDIR:-${HOME}/.local/tmp}"
PROJECT_TMP_DIR="${PROJECT_TMP_DIR:-${TMP_ROOT}/${PROJECT_ORG}/${INTERNAL_NAME}}"
RUN_ROOT="${PROJECT_TMP_DIR}/runs"
mkdir -p "${RUN_ROOT}"
RUN_ID_DIR="$(mktemp -d "${RUN_ROOT}/${INTERNAL_NAME}-XXXXXX")"
GENERATED_DIR="${RUN_ID_DIR}/generated-api"
mkdir -p "${GENERATED_DIR}"
PRESERVE_CANDIDATES=0
cleanup() {
	if [[ "${PRESERVE_CANDIDATES}" -eq 0 ]]; then
		rm -r -- "${RUN_ID_DIR}"
		return
	fi
	printf 'Generated API candidates retained for review:\n' >&2
	for snapshot in openapi.json schema.graphql schema_generated.go; do
		printf '  %s\n' "${GENERATED_DIR}/${snapshot}" >&2
	done
}
trap cleanup EXIT

CGO_ENABLED=0 go run ./src/swagger/cmd/spec-gen --output "${GENERATED_DIR}/openapi.json"
CGO_ENABLED=0 go run ./src/graphql/cmd/schema-gen \
	--go-output "${GENERATED_DIR}/schema_generated.go" \
	--sdl-output "${GENERATED_DIR}/schema.graphql"

for snapshot in openapi.json schema.graphql schema_generated.go; do
	case "${snapshot}" in
		openapi.json) committed="${PROJECT_DIR}/src/swagger/openapi.json" ;;
		*) committed="${PROJECT_DIR}/src/graphql/${snapshot}" ;;
	esac
	if [[ ! -f "${committed}" ]]; then
		echo "ERROR: committed generated API snapshot is missing: ${committed}" >&2
		exit 1
	fi
	if ! cmp -s -- "${GENERATED_DIR}/${snapshot}" "${committed}"; then
		echo "ERROR: generated API snapshot drift: ${snapshot}" >&2
		echo "Regenerate the committed snapshot from its source annotations." >&2
		PRESERVE_CANDIDATES=1
		exit 1
	fi
done
