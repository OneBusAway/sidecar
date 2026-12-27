#!/bin/sh
# Smoke-test a running sidecar and optionally wait for a required region.
set -eu

usage() {
  echo "Usage: deploy/smoke.sh [base-url] [--require-region ID [--attempts COUNT]]" >&2
  exit 2
}

base=
required_region=
attempts=
while [ "$#" -gt 0 ]; do
  case "$1" in
    --require-region)
      [ "$#" -ge 2 ] || usage
      case "$2" in
        ''|*[!0-9]*) usage ;;
      esac
      required_region="$2"
      shift 2
      ;;
    --attempts)
      [ "$#" -ge 2 ] || usage
      case "$2" in
        [1-9]|[1-9][0-9]|[1-9][0-9][0-9]) [ "$2" -le 300 ] || usage ;;
        *) usage ;;
      esac
      attempts="$2"
      shift 2
      ;;
    -*)
      usage
      ;;
    *)
      [ -z "$base" ] || usage
      base="$1"
      shift
      ;;
  esac
done
[ -n "$required_region" ] || [ -z "$attempts" ] || usage
base="${base:-http://localhost:8080}"
while [ "${base%/}" != "$base" ]; do
  base="${base%/}"
done

# status prints the HTTP status for a path. curl writes '000' via -w when
# the connection fails and exits non-zero; || true keeps set -e from aborting.
status() {
  curl --max-time 5 -s -o /dev/null -w '%{http_code}' -- "$base$1" || true
}

check() {
  path="$1"; want="$2"
  got="$(status "$path")"
  if [ "$got" != "$want" ]; then
    echo "FAIL $path -> $got (want $want)" >&2
    exit 1
  fi
  echo "ok   $path -> $got"
}

check /healthz 200
check /admin 200            # proves the SPA embedded (503 means it did not)
path="/api/v1/regions/${required_region:-1}/alerts.pb"
remaining="${attempts:-30}"

while :; do
  alerts="$(status "$path")"
  case "$alerts" in
    200)
      echo "ok   $path -> 200"
      exit 0
      ;;
    404)
      if [ -z "$required_region" ]; then
        echo "skip $path -> 404 (no regions synced yet)"
        exit 0
      fi
      remaining=$((remaining - 1))
      if [ "$remaining" -eq 0 ]; then
        echo "FAIL $path -> 404 (region did not become available)" >&2
        exit 1
      fi
      sleep 1
      ;;
    *)
      echo "FAIL $path -> $alerts" >&2
      exit 1
      ;;
  esac
done
