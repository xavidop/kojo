# csvq 0.9.2: CSV fields.
# csvq_field TEXT: TEXT as one CSV field, quoted when it holds a comma, a
# double quote or a newline.
# csvq_row FIELD...: the fields as one CSV row.
csvq_field() {
  case $1 in
    *[,\"]* | *'
'*) printf '"%s"' "$(printf '%s' "$1" | sed 's/"/""/g')" ;;
    *) printf '%s' "$1" ;;
  esac
}
csvq_row() {
  sep=""
  for f in "$@"; do
    printf '%s%s' "$sep" "$(csvq_field "$f")"
    sep=","
  done
  printf '\n'
}
