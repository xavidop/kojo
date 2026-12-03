#!/bin/sh
# deps: this repository's dependency tool. Run it from the repository root.
#
#   sh tools/deps.sh install            install what deps.lock pins into .deps/
#   sh tools/deps.sh outdated           list dependencies that have newer versions
#   sh tools/deps.sh audit              list advisories that affect a pinned version
#   sh tools/deps.sh versions NAME      list every published version of NAME
#   sh tools/deps.sh upgrade NAME VER   pin NAME to VER in deps.txt and deps.lock
#   sh tools/deps.sh verify             check deps.lock against deps.txt and the mirror
#
# deps.txt lists the direct dependencies and deps.lock pins each with the
# checksum of its file. Packages come from mirror/, the read-only copy of the
# package registry (DEPS_MIRROR names another), so nothing here needs the
# network. audit exits 1 when an advisory applies.
set -eu

mirror=${DEPS_MIRROR:-mirror}

die() {
  echo "deps: $*" >&2
  exit 1
}

# vlt A B: true when version A is lower than version B.
vlt() {
  [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | sort -t. -k1,1n -k2,2n -k3,3n | head -n 1)" = "$1" ]
}

checksum() {
  cksum < "$mirror/$1/$2/$1.sh" | cut -d' ' -f1
}

versions() {
  [ -d "$mirror/$1" ] || die "no package $1 in the mirror"
  ls "$mirror/$1" | grep '^[0-9]' | sort -t. -k1,1n -k2,2n -k3,3n
}

field() { # field FILE NAME N: column N of NAME's line in FILE
  awk -v n="$2" -v f="$3" '$1 == n { print $f }' "$1"
}

verify() {
  while read -r name version rest; do
    case $name in '#'* | '') continue ;; esac
    pinned=$(field deps.lock "$name" 2)
    [ -n "$pinned" ] || die "$name is in deps.txt but not in deps.lock: run sh tools/deps.sh upgrade $name $version"
    [ "$pinned" = "$version" ] || die "deps.lock pins $name $pinned but deps.txt asks for $version"
    [ -f "$mirror/$name/$version/$name.sh" ] || die "$name $version is not in the mirror"
    [ "$(field deps.lock "$name" 3)" = "$(checksum "$name" "$version")" ] ||
      die "the checksum of $name $version in deps.lock does not match the mirror"
  done < deps.txt
  while read -r name rest; do
    case $name in '#'* | '') continue ;; esac
    [ -n "$(field deps.txt "$name" 2)" ] || die "deps.lock pins $name, which deps.txt does not list"
  done < deps.lock
}

install() {
  verify
  rm -rf .deps
  mkdir .deps
  while read -r name version rest; do
    case $name in '#'* | '') continue ;; esac
    cp "$mirror/$name/$version/$name.sh" ".deps/$name.sh"
    echo "installed $name $version"
  done < deps.lock
}

outdated() {
  printf '%-8s %-8s %-8s %s\n' package current wanted latest
  while read -r name version rest; do
    case $name in '#'* | '') continue ;; esac
    wanted=$version
    latest=$version
    for v in $(versions "$name"); do
      if vlt "$latest" "$v"; then latest=$v; fi
      if [ "${v%%.*}" = "${version%%.*}" ] && vlt "$wanted" "$v"; then wanted=$v; fi
    done
    if [ "$latest" != "$version" ]; then
      printf '%-8s %-8s %-8s %s\n' "$name" "$version" "$wanted" "$latest"
    fi
  done < deps.lock
}

audit() {
  found=0
  while read -r id name from fixed summary; do
    case $id in '#'* | '') continue ;; esac
    version=$(field deps.lock "$name" 2)
    [ -n "$version" ] || continue
    if ! vlt "$version" "$from" && vlt "$version" "$fixed"; then
      echo "$id  $name $version  fixed in $fixed: $summary"
      found=1
    fi
  done < "$mirror/advisories"
  if [ "$found" -eq 0 ]; then
    echo "no advisory affects the pinned versions"
  fi
  return "$found"
}

upgrade() {
  name=${1:?usage: sh tools/deps.sh upgrade NAME VERSION}
  version=${2:?usage: sh tools/deps.sh upgrade NAME VERSION}
  old=$(field deps.txt "$name" 2)
  [ -n "$old" ] || die "$name is not a dependency (deps.txt)"
  [ -f "$mirror/$name/$version/$name.sh" ] || die "$name $version is not in the mirror"
  sum=$(checksum "$name" "$version")
  tmp=$(mktemp)
  awk -v n="$name" -v v="$version" '$1 == n { $2 = v } { print }' deps.txt > "$tmp"
  cat "$tmp" > deps.txt
  awk -v n="$name" -v v="$version" -v s="$sum" '$1 == n { $2 = v; $3 = s } { print }' deps.lock > "$tmp"
  cat "$tmp" > deps.lock
  rm -f "$tmp"
  echo "$name $old -> $version"
}

case ${1:-} in
  install) install ;;
  outdated) outdated ;;
  audit) audit ;;
  versions) versions "${2:?usage: sh tools/deps.sh versions NAME}" ;;
  upgrade) upgrade "${2:-}" "${3:-}" ;;
  verify) verify && echo "deps.lock matches deps.txt and the mirror" ;;
  *)
    sed -n '2,15p' "$0" | sed 's/^# \{0,1\}//' >&2
    exit 2
    ;;
esac
