# strpad 2.0.0: pad text to a width.
# pad_left WIDTH TEXT: TEXT aligned right in WIDTH columns.
# pad_right WIDTH TEXT: TEXT aligned left in WIDTH columns.
# A missing TEXT is empty.
pad_left() { printf "%${1}s" "${2-}"; }
pad_right() { printf "%-${1}s" "${2-}"; }
