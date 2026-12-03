#!/bin/sh
# notes: plain-text notes, one file per note in NOTES_DIR.
#
#   notes add TITLE            write stdin as a new note
#   notes list                 list the notes, newest first
#   notes search WORD          list the notes that contain WORD
#   notes export [--format md|json]
set -eu

lib=$(dirname "$0")/../lib
. "$lib/store.sh"
. "$lib/list.sh"
. "$lib/search.sh"
. "$lib/export.sh"

case ${1:-} in
  add) shift; notes_add "${1:?usage: notes add TITLE}" ;;
  list) notes_list ;;
  search) shift; notes_search "${1:?usage: notes search WORD}" ;;
  export)
    shift
    format=md
    if [ "${1:-}" = "--format" ]; then format=${2:?usage: notes export [--format md|json]}; fi
    notes_export "$format"
    ;;
  *)
    sed -n '2,7p' "$0" | sed 's/^# \{0,1\}//' >&2
    exit 2
    ;;
esac
