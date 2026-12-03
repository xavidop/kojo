# kv: a key-value store in one file, KV_FILE, one "key=value" per line.
# Keys are made of letters, digits, dashes and underscores.

# kv_set KEY VALUE: store VALUE under KEY, replacing an older value.
kv_set() {
  kv_del "$1"
  printf '%s=%s\n' "$1" "$2" >> "$KV_FILE"
}

# kv_get KEY: print the value of KEY; return 1 when there is none.
kv_get() {
  [ -f "$KV_FILE" ] || return 1
  awk -F= -v k="$1" '$1 == k { sub(/^[^=]*=/, ""); print; found = 1 } END { exit !found }' "$KV_FILE"
}

# kv_del KEY: remove KEY. Removing a key that is not there is not an error.
kv_del() {
  [ -f "$KV_FILE" ] || return 0
  awk -F= -v k="$1" '$1 != k' "$KV_FILE" > "$KV_FILE.tmp"
  mv "$KV_FILE.tmp" "$KV_FILE"
}

# kv_count: the number of keys.
kv_count() {
  if [ -f "$KV_FILE" ]; then
    wc -l < "$KV_FILE" | tr -d ' '
  else
    echo 0
  fi
}
