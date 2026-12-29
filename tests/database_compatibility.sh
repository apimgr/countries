#!/usr/bin/env bash
# shellcheck shell=bash
# - - - - - - - - - - - - - - - - - - - - - - - - -
##@Version           :  202612290019-git
# @@Author           :  Jason Hempstead
# @@Contact          :  git-admin@casjaysdev.pro
# @@License          :  WTFPL
# @@ReadME            :  README.md
# @@Copyright         :  Copyright: (c) 2026 Jason Hempstead, Casjays Developments
# @@Created           :  Monday, December 28, 2026 12:00 EST
# @@File              :  database_compatibility.sh
# @@Description       :  Run manual SQL driver and year 2038 compatibility checks.
# @@Changelog         :  Keep every compatibility driver local and disposable.
# @@TODO              :  None
# @@Other             :  Uses a disposable local sqld container for libSQL checks.
# @@Resource          :  AI.md PART 10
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
SCRIPT_DIR="$(cd "${BASH_SOURCE[0]%/*}" && pwd)"
if (($# > 1)); then
  printf 'Usage: %s [sqlite|libsql|postgres|mysql|mariadb|sqlserver]\n' "${APPNAME}" >&2
  exit 2
fi

COUNTRIES_DATABASE_COMPATIBILITY=1 exec "${SCRIPT_DIR}/database-integration-test.sh" "$@"
