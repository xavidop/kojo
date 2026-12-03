#!/usr/bin/env bash
# Installs kojo for the action (action.yml at the repository root) and
# writes its path to the step's outputs as `path`.
#
#   SKILLS_CI_VERSION      a release (v0.3.0, or 0.3.0) or latest
#   SKILLS_CI_KOJO_PATH    a kojo binary to use instead of installing a release
#   SKILLS_CI_ACTION_PATH  the action's own directory (github.action_path)
#
# The variables are not named KOJO_*: install.sh and kojo read some of those.
#
# A release is installed by site/public/install.sh of the same checkout of
# the action: it downloads the archive for this runner and refuses it unless
# its SHA-256 is the one the release's checksums.txt lists.
set -euo pipefail

if [ -n "${SKILLS_CI_KOJO_PATH:-}" ]; then
	case "$SKILLS_CI_KOJO_PATH" in
		/*) bin="$SKILLS_CI_KOJO_PATH" ;;
		*) bin="$PWD/$SKILLS_CI_KOJO_PATH" ;;
	esac
	if [ ! -x "$bin" ]; then
		echo "::error title=kojo skills CI::kojo-path $SKILLS_CI_KOJO_PATH is not an executable file"
		exit 1
	fi
else
	version="${SKILLS_CI_VERSION:-latest}"
	case "$version" in
		"" | latest) version="" ;;
		[0-9]*) version="v$version" ;;
	esac
	dir="${RUNNER_TEMP:-/tmp}/kojo-skills-ci/bin"
	args=(--dir "$dir")
	if [ -n "$version" ]; then
		args+=(--version "$version")
	fi
	echo "::group::Install kojo ${version:-(latest release)}"
	sh "$SKILLS_CI_ACTION_PATH/site/public/install.sh" "${args[@]}"
	echo "::endgroup::"
	bin="$dir/kojo"
fi

"$bin" version
# The action reads `kojo eval --json` and `--factory`, which older releases
# do not have.
help="$("$bin" eval --help)"
if ! grep -q -- '--factory' <<<"$help"; then
	echo "::error title=kojo skills CI::$("$bin" version | head -n 1) has no 'kojo eval --factory': use a later release"
	exit 1
fi
echo "path=$bin" >>"$GITHUB_OUTPUT"
