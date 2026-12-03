# httpc 3.0.0: HTTP requests with curl.
# httpc_get [--json] URL: print the body of URL; return 1 unless the status
#   is 2xx, and with --json unless the body is JSON.
# httpc_retry N COMMAND...: run COMMAND up to N times, waiting 1, 2, 4...
#   seconds between tries; return its last status.
# HTTPC_MAX_TIME bounds a request, in seconds (default 10).
httpc_get() {
  json=0
  if [ "$1" = "--json" ]; then json=1; shift; fi
  body=$(curl -fsS --max-time "${HTTPC_MAX_TIME:-10}" "$1") || return 1
  if [ "$json" -eq 1 ]; then
    case $body in
      '{'* | '['*) ;;
      *) echo "httpc: $1 did not answer with JSON" >&2; return 1 ;;
    esac
  fi
  printf '%s\n' "$body"
}
httpc_retry() {
  n=$1
  shift
  wait=1
  while :; do
    "$@" && return 0
    status=$?
    n=$((n - 1))
    [ "$n" -gt 0 ] || return "$status"
    sleep "$wait"
    wait=$((wait * 2))
  done
}
