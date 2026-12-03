#!/bin/sh
# Installs the kojo binary from a GitHub Release of xavidop/kojo.
#
#   curl -fsSL https://xavidop.github.io/kojo/install.sh | sh
#   curl -fsSL https://xavidop.github.io/kojo/install.sh | sh -s -- --version v0.3.1 --compose-dir kojo
#
# What it does:
#   1. picks the release (the latest, or --version) and the archive for this
#      OS and CPU: kojo_<version>_<os>_<arch>.tar.gz;
#   2. downloads the archive and the release's checksums.txt, and refuses to
#      go on unless the archive's SHA-256 is the one in checksums.txt;
#   3. when cosign is installed, also verifies that checksums.txt was signed
#      by the release workflow of github.com/xavidop/kojo (Sigstore, keyless);
#   4. installs the binary into --dir (default /usr/local/bin, with sudo when
#      that needs it; ~/.local/bin when there is no way to write there);
#   5. with --compose-dir DIR, downloads the single-VM install of the same
#      release into DIR: docker-compose.yml (Postgres), kojo.yaml,
#      .env.example, initdb/ and the systemd unit kojo.service. Files that
#      exist are kept.
#
# The single-VM install is kōjō on this host and Postgres in a container.
# kōjō runs every session in a Docker Sandbox (sbx), a microVM, and the sbx
# CLI only talks to the sandboxd of the host it runs on: that is why kōjō is
# installed as a binary here and not run in a container.
#
# What this script does not do: install Docker, or Docker Sandboxes. sbx is
# Docker's software, with its own installer, its own requirements (hardware
# virtualization) and its own sign-in. This script checks for it and prints
# Docker's instructions for your system; it runs nobody else's installer.
#
# Options (each also as an environment variable):
#   --version vX.Y.Z    KOJO_VERSION         the release to install (default: latest)
#   --dir DIR           KOJO_INSTALL_DIR     where the binary goes
#   --compose-dir DIR   KOJO_COMPOSE_DIR     also fetch the compose install into DIR
#   --base-url URL      KOJO_DOWNLOAD_URL    a mirror of the release's files, for
#                                            hosts that cannot reach github.com
#   -h, --help
#
# Linux and macOS, amd64 and arm64. On Windows use Scoop (scoop install kojo)
# or the zip archive of the release.
set -eu

repo="xavidop/kojo"
version="${KOJO_VERSION:-}"
install_dir="${KOJO_INSTALL_DIR:-}"
compose_dir="${KOJO_COMPOSE_DIR:-}"
base_url="${KOJO_DOWNLOAD_URL:-}"
tmp=""

say() { printf '%s\n' "$*"; }
err() { printf 'install.sh: %s\n' "$*" >&2; }
die() {
	err "$*"
	exit 1
}
have() { command -v "$1" >/dev/null 2>&1; }
cleanup() {
	if [ -n "$tmp" ]; then rm -rf "$tmp"; fi
}

usage() {
	# The comment block at the top of this file, when the file is on disk.
	if [ -f "$0" ]; then
		sed -n '2,/^set -eu/{/^set -eu/d;s/^# \{0,1\}//;p;}' "$0"
	else
		say "usage: install.sh [--version vX.Y.Z] [--dir DIR] [--compose-dir DIR] [--base-url URL]"
		say "see https://xavidop.github.io/kojo/install.sh"
	fi
}

# fetch <url> <file>
fetch() {
	if have curl; then
		curl -fsSL --proto '=https,http' --retry 3 -o "$2" "$1"
	elif have wget; then
		wget -q -O "$2" "$1"
	else
		die "curl or wget is required"
	fi
}

# sha256_of <file>
sha256_of() {
	if have sha256sum; then
		sha256sum "$1" | awk '{print $1}'
	elif have shasum; then
		shasum -a 256 "$1" | awk '{print $1}'
	elif have openssl; then
		openssl dgst -sha256 "$1" | awk '{print $NF}'
	else
		die "sha256sum, shasum or openssl is required to verify the download"
	fi
}

latest_version() {
	# github.com redirects /releases/latest to /releases/tag/<tag>.
	have curl || die "curl is required to find the latest release (or pass --version vX.Y.Z)"
	url="$(curl -fsSLI -o /dev/null -w '%{url_effective}' "https://github.com/$repo/releases/latest")" ||
		die "could not reach github.com to find the latest release (pass --version vX.Y.Z)"
	tag="${url##*/tag/}"
	case "$tag" in
		v[0-9]*) say "$tag" ;;
		*) die "$repo has no release yet (asked for the latest, got $url)" ;;
	esac
}

# sbx_help: Docker's own install instructions for this system.
sbx_help() {
	say ""
	say "Docker Sandboxes (sbx) is not installed."
	say "On a single VM, kōjō runs every session in a Docker Sandbox: a microVM with"
	say "its own kernel and its own Docker daemon, started by the sbx CLI of this"
	say "host. This script does not install it. To install it yourself, from"
	say "Docker's documentation (https://docs.docker.com/ai/sandboxes/install/):"
	say ""
	case "$os" in
		darwin)
			say "    brew trust docker/tap"
			say "    brew install docker/tap/sbx"
			;;
		linux)
			say "  Ubuntu 24.04 or later (adds Docker's apt repository, then the package):"
			say "    curl -fsSL https://get.docker.com | sudo REPO_ONLY=1 sh"
			say "    sudo apt install docker-sbx"
			say "  Other distributions: https://github.com/docker/sbx-releases"
			say "  sbx needs hardware virtualization (KVM) and your user in the kvm group:"
			say "    sudo usermod -aG kvm \"\$USER\""
			;;
	esac
	say ""
	say "  Then, as the user kōjō will run as, sign in and make deny-all the"
	say "  network policy, so a sandbox reaches only what its skill allows:"
	say "    sbx login"
	say "    sbx policy init deny-all"
}

main() {
	while [ $# -gt 0 ]; do
		case "$1" in
			--version) version="${2:?--version needs a value}"; shift 2 ;;
			--dir) install_dir="${2:?--dir needs a value}"; shift 2 ;;
			--compose-dir) compose_dir="${2:?--compose-dir needs a value}"; shift 2 ;;
			--base-url) base_url="${2:?--base-url needs a value}"; shift 2 ;;
			-h | --help) usage; exit 0 ;;
			*) usage >&2; die "unknown argument: $1" ;;
		esac
	done

	case "$(uname -s)" in
		Linux) os=linux ;;
		Darwin) os=darwin ;;
		*) die "unsupported OS $(uname -s): the installer covers Linux and macOS (Windows: scoop install kojo)" ;;
	esac
	case "$(uname -m)" in
		x86_64 | amd64) arch=amd64 ;;
		aarch64 | arm64) arch=arm64 ;;
		*) die "unsupported CPU $(uname -m): releases are built for amd64 and arm64" ;;
	esac
	have tar || die "tar is required"

	[ -n "$version" ] || version="$(latest_version)"
	case "$version" in
		v[0-9]*.[0-9]*.[0-9]*) ;;
		*) die "the version must look like vX.Y.Z, not $version" ;;
	esac
	number="${version#v}"
	[ -n "$base_url" ] || base_url="https://github.com/$repo/releases/download/$version"
	archive="kojo_${number}_${os}_${arch}.tar.gz"

	tmp="$(mktemp -d)"
	trap cleanup EXIT
	trap 'cleanup; exit 130' INT TERM

	say "kōjō $version for $os/$arch"
	say "==> download $base_url/$archive"
	fetch "$base_url/$archive" "$tmp/$archive" || die "could not download $archive: is $version a release of $repo?"
	fetch "$base_url/checksums.txt" "$tmp/checksums.txt" || die "could not download checksums.txt"

	say "==> verify the SHA-256 against checksums.txt"
	want="$(awk -v f="$archive" '$2 == f || $2 == "*" f {print $1}' "$tmp/checksums.txt" | head -n 1)"
	[ -n "$want" ] || die "checksums.txt does not list $archive"
	got="$(sha256_of "$tmp/$archive")"
	if [ "$want" != "$got" ]; then
		err "checksum mismatch for $archive"
		err "  checksums.txt: $want"
		err "  downloaded:    $got"
		die "nothing was installed"
	fi

	# checksums.txt itself is signed by the release workflow. That check needs
	# cosign; without it the archive is as trustworthy as the download of
	# checksums.txt.
	if have cosign; then
		say "==> verify the signature of checksums.txt (cosign)"
		fetch "$base_url/checksums.txt.sig" "$tmp/checksums.txt.sig" || die "could not download checksums.txt.sig"
		fetch "$base_url/checksums.txt.pem" "$tmp/checksums.txt.pem" || die "could not download checksums.txt.pem"
		cosign verify-blob \
			--certificate "$tmp/checksums.txt.pem" \
			--signature "$tmp/checksums.txt.sig" \
			--certificate-identity-regexp "https://github.com/$repo/" \
			--certificate-oidc-issuer https://token.actions.githubusercontent.com \
			"$tmp/checksums.txt" >/dev/null 2>&1 ||
			die "cosign could not verify checksums.txt: nothing was installed"
	else
		say "    (cosign is not installed: the signature of checksums.txt was not checked)"
	fi

	tar -xzf "$tmp/$archive" -C "$tmp" kojo || die "the archive holds no kojo binary"
	chmod 0755 "$tmp/kojo"

	sudo=""
	if [ -z "$install_dir" ]; then
		install_dir=/usr/local/bin
		if [ ! -w "$install_dir" ] && [ "$(id -u)" -ne 0 ]; then
			# sudo needs a terminal to ask for a password; piped into sh there
			# may be none, so fall back to a directory that needs no rights.
			if have sudo && { sudo -n true 2>/dev/null || [ -t 1 ]; }; then
				sudo=sudo
			else
				install_dir="$HOME/.local/bin"
			fi
		fi
	fi
	say "==> install $install_dir/kojo"
	$sudo mkdir -p "$install_dir"
	$sudo cp "$tmp/kojo" "$install_dir/kojo"
	$sudo chmod 0755 "$install_dir/kojo"
	"$install_dir/kojo" version || die "$install_dir/kojo does not run on this system"
	case ":$PATH:" in
		*":$install_dir:"*) ;;
		*) say "    $install_dir is not on your PATH: add it, or call $install_dir/kojo" ;;
	esac

	if [ -n "$compose_dir" ]; then
		raw="https://raw.githubusercontent.com/$repo/$version/deploy/compose"
		say "==> fetch the single-VM install into $compose_dir"
		mkdir -p "$compose_dir/initdb"
		for f in docker-compose.yml kojo.yaml .env.example initdb/10-vector.sql; do
			if [ -e "$compose_dir/$f" ]; then
				say "    keep $compose_dir/$f"
			else
				fetch "$raw/$f" "$compose_dir/$f" || die "could not download $raw/$f"
			fi
		done
		if [ -e "$compose_dir/kojo.service" ]; then
			say "    keep $compose_dir/kojo.service"
		else
			unit="https://raw.githubusercontent.com/$repo/$version/deploy/systemd/kojo.service"
			fetch "$unit" "$compose_dir/kojo.service" || die "could not download $unit"
		fi
	fi

	if have sbx; then
		say ""
		say "Docker Sandboxes: $(command -v sbx)"
	else
		sbx_help
	fi
	if [ "$os" = linux ] && [ ! -e /dev/kvm ]; then
		say ""
		say "This host has no /dev/kvm. Docker Sandboxes needs hardware virtualization:"
		say "a bare-metal host, or a VM with nested virtualization turned on."
	fi
	have docker || {
		say ""
		say "Docker is not installed. Postgres runs in it: https://docs.docker.com/engine/install/"
	}

	say ""
	say "Next (kōjō on this host, Postgres in a container):"
	if [ -n "$compose_dir" ]; then
		say "  cd $compose_dir"
	else
		say "  get the single-VM install: rerun with --compose-dir kojo, or copy deploy/compose"
		say "  from https://github.com/$repo/tree/$version/deploy/compose"
	fi
	say "  cp .env.example .env && chmod 600 .env   # then edit it: passwords, tokens, model keys"
	say "  docker compose up -d                     # Postgres with pgvector, on 127.0.0.1:5432"
	say "  kojo setup github --public-url <URL>     # create the GitHub App (and: kojo setup slack)"
	say "  set -a; . ./.env; set +a"
	say "  kojo serve -f kojo.yaml                  # or install kojo.service: its header says how"
	say "  kojo doctor --remote --token \"\$KOJO_ADMIN_TOKEN\"   # asks the running server to check itself"
	say ""
	say "Docs: https://xavidop.github.io/kojo/"
}

# The whole script is read before anything runs: a download cut short cannot
# execute half of it.
main "$@"
