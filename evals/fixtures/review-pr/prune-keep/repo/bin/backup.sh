#!/bin/sh
# backup SRC DIR: write SRC as DIR/backup-YYYY-MM-DD.tar.gz, then prune DIR.
set -eu

src=${1:?usage: backup SRC DIR}
dir=${2:?usage: backup SRC DIR}

mkdir -p "$dir"
tar -czf "$dir/backup-$(date +%Y-%m-%d).tar.gz" -C "$src" .
sh "$(dirname "$0")/prune.sh" "$dir"
