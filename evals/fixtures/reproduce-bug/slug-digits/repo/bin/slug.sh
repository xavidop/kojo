#!/bin/sh
# slug TEXT: print TEXT as a URL slug. See README.md for the rules.
set -eu

text=${1:?usage: slug TEXT}
printf '%s\n' "$text" |
  tr '[:upper:]' '[:lower:]' |
  sed -e 's/[^a-z]/-/g' -e 's/--*/-/g' -e 's/^-//' -e 's/-$//'
