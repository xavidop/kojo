# csvq 0.9.3: CSV fields.
# csvq_field TEXT: TEXT as one CSV field, quoted when it holds a comma, a
# double quote or a newline. A field that starts with =, +, - or @ gets a
# leading single quote, so a spreadsheet shows it instead of running it.
# csvq_row FIELD...: the fields as one CSV row.
csvq_field() {
  case $1 in
    [=+@-]*) set -- "'$1" ;;
  esac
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
