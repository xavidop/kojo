#!/bin/sh
# Tests for lib/report.sh. tests/run.sh installs the dependencies first.
. .deps/datefmt.sh
. .deps/strpad.sh
. lib/report.sh
fail=0

case $(report_header) in
  "Status report "[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]) ;;
  *) echo "report_header: got $(report_header)"; fail=1 ;;
esac
got=$(report_line billing up)
if [ "$got" != "billing          up" ]; then
  echo "report_line: got '$got'"
  fail=1
fi
exit "$fail"
