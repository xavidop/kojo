# fetch_status URL: print the JSON status of one service. A service that
# does not answer is asked again, up to three times in all.
fetch_status() {
  tries=0
  until body=$(httpc_get_json "$1"); do
    tries=$((tries + 1))
    if [ "$tries" -ge 3 ]; then
      echo "fetch: $1 did not answer after 3 tries" >&2
      return 1
    fi
    sleep $((tries * 2))
  done
  printf '%s\n' "$body"
}
