# notes_export FORMAT: every note on stdout, as Markdown (md) or as a JSON
# array of {"name": ..., "text": ...} objects (json).
notes_export() {
  case $1 in
    md)
      for f in "$NOTES_DIR"/*.txt; do
        [ -e "$f" ] || continue
        printf '## %s\n\n' "$(basename "$f" .txt)"
        cat "$f"
        printf '\n'
      done
      ;;
    json)
      sep=""
      printf '['
      for f in "$NOTES_DIR"/*.txt; do
        [ -e "$f" ] || continue
        text=$(sed -e 's/\\/\\\\/g' -e 's/"/\\"/g' "$f" | awk '{ printf "%s%s", sep, $0; sep = "\\n" }')
        printf '%s{"name":"%s","text":"%s"}' "$sep" "$(basename "$f" .txt)" "$text"
        sep=","
      done
      printf ']\n'
      ;;
    *)
      echo "notes: unknown export format $1 (md or json)" >&2
      return 2
      ;;
  esac
}
