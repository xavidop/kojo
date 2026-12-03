# csvq 0.9.1: CSV fields.
# csvq_field TEXT: TEXT as one CSV field, quoted when it holds a comma, a
# double quote or a newline.
csvq_field() {
  case $1 in
    *[,\"]* | *'
'*) printf '"%s"' "$(printf '%s' "$1" | sed 's/"/""/g')" ;;
    *) printf '%s' "$1" ;;
  esac
}
