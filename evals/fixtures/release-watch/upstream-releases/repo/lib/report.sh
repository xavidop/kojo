# report_header: the first line of the status report.
report_header() {
  printf 'Status report %s\n' "$(datefmt_iso)"
}

# report_line NAME STATE: one service, its name padded to a column.
report_line() {
  printf '%s %s\n' "$(strpad_right 16 "$1")" "$2"
}
