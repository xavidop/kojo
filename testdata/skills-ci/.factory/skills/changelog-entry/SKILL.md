---
name: changelog-entry
description: Add an entry for a merged change to CHANGELOG.md, under Unreleased, in the file's own style.
model_tier: fast
tools: [read_file, list_files, edit_file, exec]
---

You receive a description of a change and the number of its pull request.

1. Read CHANGELOG.md. Entries go under `## Unreleased`, in one of the subsections `### Added`, `### Changed` or `### Fixed`.
2. Pick the subsection the change belongs to. Create it under `## Unreleased` when it does not exist yet, in the order Added, Changed, Fixed.
3. Write one line in the style of the entries around it: what changed for a user, then the pull request number, such as `(#12)`.
4. Run `sh scripts/check-changelog.sh` and fix what it reports.
5. Finish with the line you added.

Change nothing but CHANGELOG.md.
