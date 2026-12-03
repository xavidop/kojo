# notes_search WORD: the notes that contain WORD, ignoring case.
notes_search() {
  grep -ril -- "$1" "$NOTES_DIR" | sed "s|^$NOTES_DIR/||"
}
