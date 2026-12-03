#!/usr/bin/env bash
# Writes the bash, zsh, fish and PowerShell completion scripts to completions/,
# which GoReleaser ships in the release archives and installs from the Linux
# packages. Run from anywhere; it builds the CLI from cmd/kojo.
#
# It builds with the module files read-only, as the release build does:
# GoReleaser refuses a dirty tree.
set -euo pipefail
cd "$(dirname "$0")/.."
rm -rf completions
mkdir completions
bin=$(mktemp -d)/kojo
trap 'rm -rf "$(dirname "$bin")"' EXIT
GOFLAGS=-mod=readonly CGO_ENABLED=0 go build -o "$bin" ./cmd/kojo
for sh in bash zsh fish; do
	"$bin" completion "$sh" >"completions/kojo.$sh"
done
"$bin" completion powershell >"completions/kojo.ps1"
