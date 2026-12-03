# strpad 1.2.1: pad text to a width.
# strpad_left WIDTH TEXT: TEXT aligned right in WIDTH columns.
# strpad_right WIDTH TEXT: TEXT aligned left in WIDTH columns.
# A missing TEXT is empty.
strpad_left() { printf "%${1}s" "${2-}"; }
strpad_right() { printf "%-${1}s" "${2-}"; }
