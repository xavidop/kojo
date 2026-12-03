# httpc 2.3.1: HTTP requests with curl.
# httpc_get URL: print the body of URL; return 1 unless the status is 2xx.
# httpc_get_json URL: like httpc_get, and return 1 unless the body is JSON.
# HTTPC_TIMEOUT bounds a request, in seconds (default 10).
httpc_get() {
  curl -fsS --max-time "${HTTPC_TIMEOUT:-10}" "$1"
}
httpc_get_json() {
  body=$(httpc_get "$1") || return 1
  case $body in
    '{'* | '['*) printf '%s\n' "$body" ;;
    *) echo "httpc: $1 did not answer with JSON" >&2; return 1 ;;
  esac
}
