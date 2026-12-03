#!/bin/sh
# status FILE: print a status report of the services listed in FILE, one
# "NAME URL" per line. A service is "up" when its status URL answers JSON.
set -eu

here=$(dirname "$0")/..
. "$here/.deps/httpc.sh"
. "$here/.deps/datefmt.sh"
. "$here/.deps/strpad.sh"
. "$here/lib/fetch.sh"
. "$here/lib/report.sh"

HTTPC_TIMEOUT=5
export HTTPC_TIMEOUT

report_header
while read -r name url; do
  if fetch_status "$url" >/dev/null; then
    report_line "$name" up
  else
    report_line "$name" down
  fi
done < "${1:?usage: status FILE}"
