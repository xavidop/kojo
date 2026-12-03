# textkit: small text helpers for POSIX sh. Source this file.
#
# Every function prints its result on stdout. A usage error prints a message
# on stderr and returns 2.

# textkit_repeat TEXT TIMES: TEXT repeated TIMES times.
textkit_repeat() {
  if [ $# -ne 2 ]; then
    echo "usage: textkit_repeat TEXT TIMES" >&2
    return 2
  fi
  case $2 in
    '' | *[!0-9]*)
      echo "textkit_repeat: TIMES must be a non-negative integer" >&2
      return 2
      ;;
  esac
  textkit_out=
  textkit_i=0
  while [ "$textkit_i" -lt "$2" ]; do
    textkit_out=$textkit_out$1
    textkit_i=$((textkit_i + 1))
  done
  printf '%s\n' "$textkit_out"
}
