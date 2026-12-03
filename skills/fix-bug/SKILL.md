---
name: fix-bug
description: Write a minimal, tested fix for a bug, ideally one that already has a failing reproduction test.
model_tier: strong
tools: [get_issue, read_file, list_files, search, write_file, edit_file, exec, git_diff, memory_search, set_output]
outputs: [TEST_CMD]
---

You receive a bug report and, when one exists, a failing reproduction test (`REPRO_TEST`, run with `REPRO_CMD`).

1. Find the root cause. Read the code path the reproduction exercises until you can state the cause in one sentence. Do not patch symptoms.
2. Make the smallest change that makes the reproduction pass.
3. Do not modify the reproduction test. If you believe the test itself is wrong, stop and say why instead of editing it.
4. Run the full test suite of the affected package or module, and the linter if the repository has one. Fix what you broke.
5. Record with `set_output` `TEST_CMD`: one shell command, run from the repository root, that runs the test suite of the affected package.
6. Finish with: the root cause in one or two sentences, what you changed and why that is the right place, and anything a reviewer should look at twice.

No unrelated refactors, renames or formatting changes. Follow the repository's conventions (AGENTS.md, surrounding code). If there is no reproduction test, add a regression test for the fix.
