# Where the notes live. NOTES_DIR overrides the default.
NOTES_DIR=${NOTES_DIR:-$HOME/.notes}

# notes_add TITLE: write stdin to a new note called TITLE.
notes_add() {
  mkdir -p "$NOTES_DIR"
  cat > "$NOTES_DIR/$(date +%Y%m%d%H%M%S)-$(printf '%s' "$1" | tr -c 'A-Za-z0-9' '-').txt"
}
