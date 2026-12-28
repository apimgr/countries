#!/usr/bin/env bash
set -euo pipefail

value=${OFFICIAL_SITE:-}
if [[ -z "$value" ]]; then
  exit 0
fi

case "$value" in
  http://*) authority=${value#http://} ;;
  https://*) authority=${value#https://} ;;
  *)
    printf '%s\n' 'OFFICIAL_SITE must be an http:// or https:// URL' >&2
    exit 1
    ;;
esac

authority=${authority%%[/?#]*}
if [[ -z "$authority" ]]; then
  printf '%s\n' 'OFFICIAL_SITE must include a host' >&2
  exit 1
fi

allowed='ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~:/?#[]@!$&'"'"'()*+,;=%'
for ((index = 0; index < ${#value}; index++)); do
  character=${value:index:1}
  if [[ "$allowed" != *"$character"* ]]; then
    printf '%s\n' 'OFFICIAL_SITE contains a character outside the URL character set' >&2
    exit 1
  fi
done
