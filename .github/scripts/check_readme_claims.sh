#!/usr/bin/env bash
# Fails when the README (or the file given as $1) names something the CLI does
# not have. Two checks:
#
#   1. Commands. Every `kojo <command>` the file names must exist in the
#      command tree that `kojo --help` prints (and `kojo <command> --help`
#      for subcommands), under any of its headings: "Available Commands:"
#      or the title of a command group. A command is "named" where a reader would run it:
#      an inline code span that starts with `kojo `, or `kojo` in command
#      position on a line of a fenced code block (the start of the line,
#      after `$ `, `sudo `, `&&`, `||`, `|`, `;` or `$(`). Words after a
#      command that has no subcommands are arguments and are not checked.
#
#   2. Guarded words. The words below may appear only on a line that also
#      says "planned", or inside a section whose heading says "planned".
#      Matching is whole-word and case-insensitive. Add a word when a planned
#      capability is documented before it lands; remove it when it ships.
#
# The binary is built from ./cmd/kojo unless KOJO_BIN names one already built
# (check_docs_claims.sh builds it once for every file).
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "$root"

file="${1:-README.md}"
# Nothing is guarded today. The form is word|word|word.
words=''

if [ ! -f "$file" ]; then
	echo "check-readme-claims: $file not found" >&2
	exit 1
fi
command -v python3 >/dev/null || { echo "check-readme-claims: python3 is required" >&2; exit 1; }

bin="${KOJO_BIN:-}"
if [ -z "$bin" ]; then
	tmp="$(mktemp -d)"
	trap 'rm -rf "$tmp"' EXIT
	bin="$tmp/kojo"
	go build -o "$bin" ./cmd/kojo
fi

# 1. Commands.
python3 - "$bin" "$file" <<'PY'
import re
import subprocess
import sys

binary, path = sys.argv[1], sys.argv[2]
WORD = re.compile(r"[a-z][a-z0-9-]*")
# kojo in command position on a line of a fenced block.
FENCED = re.compile(r"(?:^\s*(?:[$>]\s+)?(?:sudo\s+)?|&&\s*|\|\|?\s*|;\s*|\$\(\s*)kojo((?:[ \t]+\S+)*)")
_cache = {}


# Headings of cobra's help that do not list commands. Every other heading
# does: "Available Commands:", "Additional Commands:" and the titles of the
# command groups ("Run kōjō:", "Set up and check:").
NOT_COMMANDS = {"Usage:", "Aliases:", "Examples:", "Flags:", "Global Flags:", "Additional help topics:"}


def subcommands(args):
    """The subcommands `kojo <args> --help` lists (cobra's help layout: a
    heading at the start of a line, then one indented name per line)."""
    key = tuple(args)
    if key not in _cache:
        out = subprocess.run([binary, *args, "--help"], capture_output=True, text=True, check=False)
        names, inside, usage = set(), False, False
        for line in (out.stdout + "\n" + out.stderr).splitlines():
            if re.match(r"^\S.*:\s*$", line):
                # The description above "Usage:" is prose and may end in a colon.
                usage = usage or line.strip() == "Usage:"
                inside = usage and line.strip() not in NOT_COMMANDS
                continue
            if inside:
                m = re.match(r"^\s+([a-z][a-z0-9-]*)(\s|$)", line)
                if m:
                    names.add(m.group(1))
                else:
                    inside = False
        _cache[key] = names
    return _cache[key]


def unknown(tokens):
    """The first command path in tokens that does not exist, or None."""
    walked, known = [], subcommands([])
    for raw in tokens:
        tok = raw.strip("`'\",.;:)")
        if not WORD.fullmatch(tok) or not known:
            return None  # a flag, a path, an argument, or a leaf command
        if tok not in known:
            return " ".join(["kojo", *walked, tok])
        walked.append(tok)
        known = subcommands(walked)
    return None


if not subcommands([]):
    sys.exit(f"check-readme-claims: `{binary} --help` lists no commands")

offenders, fence = [], False
with open(path, encoding="utf-8") as f:
    for number, line in enumerate(f, 1):
        stripped = line.lstrip()
        if stripped.startswith("```") or stripped.startswith("~~~"):
            fence = not fence
            continue
        if fence:
            claims = [m.group(1).split() for m in FENCED.finditer(line)]
        else:
            claims = [s.split()[1:] for s in re.findall(r"`([^`]+)`", line) if s.split()[:1] == ["kojo"]]
        for tokens in claims:
            bad = unknown(tokens)
            if bad:
                offenders.append(f"{number}: `{bad}` is not a command of the CLI")

if offenders:
    print(f"check-readme-claims: {path} names commands that do not exist:", file=sys.stderr)
    print("\n".join(offenders), file=sys.stderr)
    sys.exit(1)
PY

# 2. Guarded words. Drop every line that is allowed to mention a future
#    capability, then look for the words in what is left. A heading containing
#    "planned" opens an allowed section that lasts until the next heading of
#    the same or a higher level. Headings inside code fences are not headings.
if [ -n "$words" ]; then
	offenders="$(
		awk '
			/^```/ { fence = !fence }
			!fence && /^#+ / {
				match($0, /^#+/)
				level = RLENGTH
				if (planned_level && level <= planned_level) planned_level = 0
				if (tolower($0) ~ /planned/ && !planned_level) planned_level = level
			}
			planned_level { next }
			tolower($0) ~ /planned/ { next }
			{ printf "%d:%s\n", NR, $0 }
		' "$file" | grep -wiE "$words" || true
	)"
	if [ -n "$offenders" ]; then
		echo "check-readme-claims: $file claims unshipped capabilities outside a 'planned' line or section:" >&2
		printf '%s\n' "$offenders" >&2
		exit 1
	fi
fi
echo "check-readme-claims: $file ok"
