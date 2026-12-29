#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612290019-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  WTFPL
# @@ReadME            :  README.md
# @@Copyright         :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created           :  Sunday, December 27, 2026 11:28 EST
# @@File              :  database-integration-test.sh
# @@Description       :  Run database integration and compatibility checks in isolated containers.
# @@Changelog         :  Test the local libSQL container in the isolated compatibility matrix.
# @@TODO              :  None
# @@Other             :  Requires Docker and local database images.
# @@Resource          :  AI.md PART 10 and PART 28
# @@Terminal App      :  no
# @@sudo/root         :  no
# @@Template          :  shell/bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
# shellcheck disable=SC1001,SC1003,SC2001,SC2003,SC2016,SC2031,SC2090,SC2115,SC2120,SC2155,SC2199,SC2229,SC2317,SC2329
# - - - - - - - - - - - - - - - - - - - - - - - - -

set -euo pipefail

APPNAME="${0##*/}"
# shellcheck disable=SC2034
VERSION="202612290019-git"
# shellcheck disable=SC2034
RUN_USER="${USER:-unknown}"
# shellcheck disable=SC2034
SET_UID="${UID:-$(id -u)}"
SCRIPT_SRC_DIR="$(cd "${BASH_SOURCE[0]%/*}" && pwd)"
# shellcheck source=tests/common.sh
source "${SCRIPT_SRC_DIR}/common.sh"
PROJECT_DIR="$(cd "${SCRIPT_SRC_DIR}/.." && pwd)"
PROJECT_NAME="$(awk -F ': *' '$1 == "project_name" { print $2; exit }' "${PROJECT_DIR}/IDEA.md")"
PROJECT_ORG="$(awk -F ': *' '$1 == "project_org" { print $2; exit }' "${PROJECT_DIR}/IDEA.md")"
INTERNAL_NAME="$(awk -F ': *' '$1 == "internal_name" { print $2; exit }' "${PROJECT_DIR}/IDEA.md")"
if [[ ! "${PROJECT_NAME}" =~ ^[A-Za-z0-9._-]+$ || ! "${PROJECT_ORG}" =~ ^[A-Za-z0-9._-]+$ || ! "${INTERNAL_NAME}" =~ ^[A-Za-z0-9._-]+$ ]]; then
  printf '%s\n' 'IDEA.md must define safe project_name, project_org, and internal_name values.' >&2
  exit 1
fi
cd "${PROJECT_DIR}"
PROJECT_TMP_DIR="${TMPDIR:-${HOME}/.local/tmp}/${PROJECT_ORG}/${INTERNAL_NAME}"
GO_MOD_CACHE="$PROJECT_TMP_DIR/go/mod"
GO_BUILD_CACHE="$PROJECT_TMP_DIR/go/build"
TOOLCHAIN_IMAGE="${COUNTRIES_GO_IMAGE:-casjaysdev/go:latest}"
DATABASES=(postgres mysql mariadb sqlserver)
NETWORK_NAME=""
DATABASE_CONTAINER=""
TEST_CONTAINER=""
RUN_DIR=""
ENV_FILE=""
CREATED_NETWORK=0
CREATED_DATABASE=0

__random_suffix() {
  od -An -N4 -tx1 /dev/urandom | tr -d ' \n'
}

__cleanup() {
  local result=$?
  trap - EXIT INT TERM
  if ((CREATED_DATABASE)); then
    docker rm -f -- "$DATABASE_CONTAINER" >/dev/null 2>&1 || result=1
  fi
  if ((CREATED_NETWORK)); then
    docker network rm -- "$NETWORK_NAME" >/dev/null 2>&1 || result=1
  fi
  if [[ -n "$ENV_FILE" && -f "$ENV_FILE" ]]; then
    rm -- "$ENV_FILE" || result=1
  fi
  if [[ -n "$RUN_DIR" && -d "$RUN_DIR" ]]; then
    rm -r -- "$RUN_DIR" || result=1
  fi
  exit "$result"
}

trap __cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

if (($# > 1)); then
  if __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
    printf 'Usage: %s [sqlite|postgres|mysql|mariadb|sqlserver]\n' "${APPNAME}" >&2
  else
    printf 'Usage: %s [libsql|postgres|mysql|mariadb|sqlserver]\n' "${APPNAME}" >&2
  fi
  exit 2
fi
if (($# == 1)); then
  if [[ "$1" == libsql ]] && __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
    printf '%s\n' 'Database compatibility tests use disposable local databases and do not connect to managed libSQL services.' >&2
    exit 2
  fi
  case "$1" in
    libsql | postgres | mysql | mariadb | sqlserver) DATABASES=("$1") ;;
    sqlite)
      if __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
        DATABASES=(sqlite)
      else
        printf '%s\n' 'SQLite is available only in the database compatibility suite.' >&2
        exit 2
      fi
      ;;
    *)
      printf 'Unsupported remote database integration driver: %s\n' "$1" >&2
      if __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
        printf 'Usage: %s [sqlite|postgres|mysql|mariadb|sqlserver]\n' "${APPNAME}" >&2
      else
        printf 'Usage: %s [sqlite|libsql|postgres|mysql|mariadb|sqlserver]\n' "${APPNAME}" >&2
      fi
      exit 2
      ;;
  esac
fi

if __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
  if (($# == 0)); then
    DATABASES=(sqlite libsql postgres mysql mariadb sqlserver)
  fi
  TEST_TAGS="database_integration database_compatibility"
  TEST_PATTERN='^TestDatabase2038Compatibility$'
  SUITE_NAME='database compatibility'
else
  TEST_TAGS=database_integration
  TEST_PATTERN='^TestRemoteDatabaseIntegration$'
  SUITE_NAME='remote database integration'
fi

if ! command -v docker >/dev/null 2>&1; then
  printf '%s\n' 'Docker is required for database checks.' >&2
  exit 1
fi
docker info >/dev/null 2>&1 || {
  printf '%s\n' 'The Docker daemon is unavailable.' >&2
  exit 1
}

images=("$TOOLCHAIN_IMAGE")
for database in "${DATABASES[@]}"; do
  case "$database" in
    libsql)
      if __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
        images+=(ghcr.io/tursodatabase/libsql-server:latest)
      fi
      ;;
    postgres) images+=(postgres:18-alpine) ;;
    mysql) images+=(mysql:8.4) ;;
    mariadb) images+=(mariadb:11.8) ;;
    sqlserver) images+=(mcr.microsoft.com/mssql/server:2022-latest) ;;
  esac
done
for image in "${images[@]}"; do
  if ! docker image inspect "$image" >/dev/null 2>&1; then
    printf 'Required local Docker image is not available: %s\n' "$image" >&2
    printf '%s\n' 'The script does not pull images.' >&2
    exit 1
  fi
done

mkdir -p -- "$PROJECT_TMP_DIR" "$GO_MOD_CACHE" "$GO_BUILD_CACHE"
RUN_DIR="$(mktemp -d "$PROJECT_TMP_DIR/database-integration.XXXXXXXX")"
chmod 700 -- "$RUN_DIR"
umask 077

for database in "${DATABASES[@]}"; do
  if [[ "$database" == sqlite ]]; then
    ENV_FILE="$RUN_DIR/remote-db-sqlite.env"
    printf 'COUNTRIES_REMOTE_DB_DRIVER=sqlite\nCOUNTRIES_REMOTE_DB_DSN=sqlite\n' >"$ENV_FILE"
    chmod 600 -- "$ENV_FILE"
    TEST_CONTAINER="${PROJECT_NAME}-dbtest-sqlite-$(__random_suffix)"
    printf '%s\n' 'Running database compatibility checks for sqlite.'
    if ! timeout -k 30s 1800s docker run --rm --no-healthcheck --name "$TEST_CONTAINER" --memory=4g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
      --volume "$PWD:/app:ro" \
      --volume "$GO_MOD_CACHE:/usr/local/share/go/pkg/mod" \
      --volume "$GO_BUILD_CACHE:/usr/local/share/go/cache" \
      --workdir /app \
      --env CGO_ENABLED=0 --env GOFLAGS=-buildvcs=false --env GOPROXY=off \
      "$TOOLCHAIN_IMAGE" sh -c 'go test -mod=readonly -p 1 -tags "$1" -run "$2" -count=1 ./src/database' _ "$TEST_TAGS" "$TEST_PATTERN"; then
      exit 1
    fi
    rm -- "$ENV_FILE"
    ENV_FILE=""
    continue
  fi
  if [[ "$database" == libsql ]] && ! __is_true "${COUNTRIES_DATABASE_COMPATIBILITY:-}"; then
    if [[ -z "${COUNTRIES_LIBSQL_TEST_URL:-}" || -z "${COUNTRIES_LIBSQL_TEST_TOKEN:-}" ]]; then
      printf '%s\n' 'The libsql integration requires COUNTRIES_LIBSQL_TEST_URL and COUNTRIES_LIBSQL_TEST_TOKEN.' >&2
      exit 1
    fi
    if [[ "$COUNTRIES_LIBSQL_TEST_URL" == *$'\n'* || "$COUNTRIES_LIBSQL_TEST_URL" == *$'\r'* ||
      "$COUNTRIES_LIBSQL_TEST_TOKEN" == *$'\n'* || "$COUNTRIES_LIBSQL_TEST_TOKEN" == *$'\r'* ]]; then
      printf '%s\n' 'The libsql integration URL and token must each fit on one line.' >&2
      exit 1
    fi
    ENV_FILE="$RUN_DIR/remote-db-libsql.env"
    CACHE_KEY="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
    : >"$ENV_FILE"
    printf 'COUNTRIES_REMOTE_DB_DRIVER=libsql\nCOUNTRIES_REMOTE_DB_DSN=%s\nCOUNTRIES_REMOTE_DB_TOKEN=%s\nCOUNTRIES_REMOTE_DB_CACHE_KEY=%s\n' \
      "$COUNTRIES_LIBSQL_TEST_URL" "$COUNTRIES_LIBSQL_TEST_TOKEN" "$CACHE_KEY" >>"$ENV_FILE"
    chmod 600 -- "$ENV_FILE"
    TEST_CONTAINER="${PROJECT_NAME}-dbtest-libsql-$(__random_suffix)"
    printf 'Running %s checks for libsql.\n' "$SUITE_NAME"
    if ! timeout -k 30s 1800s docker run --rm --no-healthcheck --name "$TEST_CONTAINER" --memory=4g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
      --volume "$PWD:/app:ro" \
      --volume "$GO_MOD_CACHE:/usr/local/share/go/pkg/mod" \
      --volume "$GO_BUILD_CACHE:/usr/local/share/go/cache" \
      --workdir /app \
      --env CGO_ENABLED=0 --env GOFLAGS=-buildvcs=false --env GOPROXY=off \
      "$TOOLCHAIN_IMAGE" sh -c 'go test -mod=readonly -p 1 -tags "$1" -run "$2" -count=1 ./src/database' _ "$TEST_TAGS" "$TEST_PATTERN"; then
      exit 1
    fi
    rm -- "$ENV_FILE"
    ENV_FILE=""
    continue
  fi
  ENV_FILE="$RUN_DIR/remote-db-${database}.env"
  suffix="$(__random_suffix)"
  NETWORK_NAME="${PROJECT_NAME}-dbnet-${suffix}"
  DATABASE_CONTAINER="${PROJECT_NAME}-db-${database}-${suffix}"
  TEST_CONTAINER="${PROJECT_NAME}-dbtest-${suffix}"
  DB_PASSWORD=""
  CACHE_KEY=""
  if [[ "$database" != libsql ]]; then
    DB_PASSWORD="Aa1$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')"
    CACHE_KEY="$(od -An -N32 -tx1 /dev/urandom | tr -d ' \n')"
  fi
  DB_NAME=countries
  DB_USER=countries

  : >"$ENV_FILE"
  case "$database" in
    libsql)
      DB_DRIVER=libsql
      DB_DSN="http://remote-db:8080"
      ;;
    postgres)
      printf 'POSTGRES_DB=%s\nPOSTGRES_USER=%s\nPOSTGRES_PASSWORD=%s\n' "$DB_NAME" "$DB_USER" "$DB_PASSWORD" >>"$ENV_FILE"
      DB_DRIVER=pgx
      DB_DSN="postgres://${DB_USER}:${DB_PASSWORD}@remote-db:5432/${DB_NAME}?sslmode=disable"
      ;;
    mysql | mariadb)
      printf 'MYSQL_DATABASE=%s\nMYSQL_USER=%s\nMYSQL_PASSWORD=%s\nMYSQL_ROOT_PASSWORD=%s\n' "$DB_NAME" "$DB_USER" "$DB_PASSWORD" "$DB_PASSWORD" >>"$ENV_FILE"
      DB_DRIVER=mysql
      DB_DSN="mysql://${DB_USER}:${DB_PASSWORD}@remote-db:3306/${DB_NAME}?parseTime=true&tls=require"
      ;;
    sqlserver)
      printf 'ACCEPT_EULA=Y\nMSSQL_PID=Developer\nMSSQL_SA_PASSWORD=%s\n' "$DB_PASSWORD" >>"$ENV_FILE"
      DB_DRIVER=sqlserver
      DB_DSN="sqlserver://sa:${DB_PASSWORD}@remote-db:1433?database=${DB_NAME}&encrypt=disable"
      ;;
  esac
  chmod 600 -- "$ENV_FILE"

  if docker network create --internal --driver bridge "$NETWORK_NAME" >/dev/null; then
    CREATED_NETWORK=1
  else
    printf 'Could not create the isolated network for %s.\n' "$database" >&2
    exit 1
  fi

  case "$database" in
    libsql)
      timeout -k 30s 3600s docker run \
        --rm --detach --no-healthcheck --name "$DATABASE_CONTAINER" \
        --network "$NETWORK_NAME" --network-alias remote-db \
        --memory=2g --cpus=2 --cpu-shares=256 --env SQLD_NODE=primary \
        ghcr.io/tursodatabase/libsql-server:latest >/dev/null
      ;;
    postgres)
      timeout -k 30s 3600s docker run \
        --rm --detach --no-healthcheck --name "$DATABASE_CONTAINER" \
        --network "$NETWORK_NAME" --network-alias remote-db \
        --memory=3g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
        postgres:18-alpine >/dev/null
      ;;
    mysql)
      timeout -k 30s 3600s docker run \
        --rm --detach --no-healthcheck --name "$DATABASE_CONTAINER" \
        --network "$NETWORK_NAME" --network-alias remote-db \
        --memory=3g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
        mysql:8.4 >/dev/null
      ;;
    mariadb)
      timeout -k 30s 3600s docker run \
        --rm --detach --no-healthcheck --name "$DATABASE_CONTAINER" \
        --network "$NETWORK_NAME" --network-alias remote-db \
        --memory=3g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
        mariadb:11.8 >/dev/null
      ;;
    sqlserver)
      timeout -k 30s 3600s docker run \
        --rm --detach --no-healthcheck --name "$DATABASE_CONTAINER" \
        --network "$NETWORK_NAME" --network-alias remote-db \
        --memory=4g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
        mcr.microsoft.com/mssql/server:2022-latest >/dev/null
      ;;
  esac
  CREATED_DATABASE=1
  database_ip="$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$DATABASE_CONTAINER")"
  if [[ ! "$database_ip" =~ ^[0-9]+\.[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    printf 'Could not determine the isolated %s container address.\n' "$database" >&2
    exit 1
  fi
  DB_DSN="${DB_DSN/remote-db/$database_ip}"
  printf 'COUNTRIES_REMOTE_DB_DRIVER=%s\nCOUNTRIES_REMOTE_DB_DSN=%s\nCOUNTRIES_REMOTE_DB_CACHE_KEY=%s\n' "$DB_DRIVER" "$DB_DSN" "$CACHE_KEY" >>"$ENV_FILE"

  ready=0
  if [[ "$database" == libsql ]]; then
    ready=1
  else
    for ((attempt = 0; attempt < 120; attempt++)); do
      case "$database" in
        postgres)
          if timeout -k 5s 10s docker exec --env "PGPASSWORD=$DB_PASSWORD" \
            "$DATABASE_CONTAINER" psql -h 127.0.0.1 -U "$DB_USER" -d "$DB_NAME" \
            -Atqc 'SELECT 1' >/dev/null 2>&1; then
            ready=1
          fi
          ;;
        mysql)
          if timeout -k 5s 10s docker exec --env "MYSQL_PWD=$DB_PASSWORD" \
            "$DATABASE_CONTAINER" mysql --protocol=tcp -h 127.0.0.1 -u "$DB_USER" \
            "$DB_NAME" -Nse 'SELECT 1' >/dev/null 2>&1; then
            ready=1
          fi
          ;;
        mariadb)
          if timeout -k 5s 10s docker exec --env "MYSQL_PWD=$DB_PASSWORD" \
            "$DATABASE_CONTAINER" mariadb --protocol=tcp -h 127.0.0.1 -u "$DB_USER" \
            "$DB_NAME" -Nse 'SELECT 1' >/dev/null 2>&1; then
            ready=1
          fi
          ;;
        sqlserver)
          if timeout -k 5s 10s docker exec "$DATABASE_CONTAINER" /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa -P "$DB_PASSWORD" -Q 'SELECT 1' -b >/dev/null 2>&1; then
            timeout -k 5s 10s docker exec "$DATABASE_CONTAINER" \
              /opt/mssql-tools18/bin/sqlcmd -C -S localhost -U sa -P "$DB_PASSWORD" \
              -Q "IF DB_ID(N'countries') IS NULL CREATE DATABASE countries" -b >/dev/null
            ready=1
          fi
          ;;
      esac
      ((ready)) && break
      sleep 2
    done
  fi
  if ((! ready)); then
    printf 'Timed out waiting for the local %s service.\n' "$database" >&2
    case "$database" in
      mysql | mariadb)
        client=mysql
        [[ "$database" == mariadb ]] && client=mariadb
        docker exec --env MYSQL_PWD="$DB_PASSWORD" "$DATABASE_CONTAINER" "$client" --protocol=tcp -h 127.0.0.1 -u "$DB_USER" "$DB_NAME" -Nse 'SELECT 1' >&2 || true
        ;;
    esac
    exit 1
  fi

  printf 'Running %s checks for %s.\n' "$SUITE_NAME" "$database"
  if ! timeout -k 30s 1800s docker run --rm --no-healthcheck --name "$TEST_CONTAINER" --network "$NETWORK_NAME" --memory=4g --cpus=2 --cpu-shares=256 --env-file "$ENV_FILE" \
    --volume "$PWD:/app:ro" \
    --volume "$GO_MOD_CACHE:/usr/local/share/go/pkg/mod" \
    --volume "$GO_BUILD_CACHE:/usr/local/share/go/cache" \
    --workdir /app \
    --env CGO_ENABLED=0 --env GOFLAGS=-buildvcs=false --env GOPROXY=off \
    "$TOOLCHAIN_IMAGE" sh -c 'go test -mod=readonly -p 1 -tags "$1" -run "$2" -count=1 ./src/database' _ "$TEST_TAGS" "$TEST_PATTERN"; then
    docker logs "$DATABASE_CONTAINER" >&2
    exit 1
  fi
  docker rm -f -- "$DATABASE_CONTAINER" >/dev/null
  CREATED_DATABASE=0
  docker network rm -- "$NETWORK_NAME" >/dev/null
  CREATED_NETWORK=0
  rm -- "$ENV_FILE"
  ENV_FILE=""
done

printf '%s checks passed for %s.\n' "$SUITE_NAME" "${DATABASES[*]}"
