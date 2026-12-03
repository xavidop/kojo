# logfmt 3.4.0: key=value log lines.
# logfmt_kv KEY VALUE...: the pairs as one line, values with spaces quoted.
logfmt_kv() {
  line=""
  while [ $# -ge 2 ]; do
    case $2 in
      *' '* | '') v="\"$2\"" ;;
      *) v=$2 ;;
    esac
    line="$line${line:+ }$1=$v"
    shift 2
  done
  printf '%s\n' "$line"
}
