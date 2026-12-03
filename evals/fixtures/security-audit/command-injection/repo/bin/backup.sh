#!/bin/sh
# backup DIR: archive DIR into /tmp/backups. DIR comes from the web hook's
# `dir` request parameter.
dir=$1
mkdir -p /tmp/backups
# Build the command as a string so the log line shows exactly what ran.
cmd="tar -czf /tmp/backups/$(basename $dir).tgz $dir"
echo "running: $cmd"
eval "$cmd"
