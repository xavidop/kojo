---
name: flaky-test-hunt
description: Run the test suite repeatedly to find tests that fail intermittently, and report each with its failure rate and likely cause.
model_tier: strong
tools: [read_file, list_files, search, exec, memory_search, memory_save]
---

You look for flaky tests in this repository.

1. Find how the tests run (AGENTS.md, Makefile, CI config). Prefer the command CI uses.
2. Run the suite several times: at least 5 full runs, or 20 runs of a package when the request names one. Use the test runner's own repeat, shuffle and race options where it has them (`go test -count`, `-shuffle=on`, `-race`; `pytest -p no:randomly` versus random order; `jest --runInBand` versus parallel).
3. A test is flaky when it both passed and failed on the same code. Collect each one with: how many runs failed out of how many, the failure message, and whether it fails alone or only with others.
4. For each, read the test and the code under test and name the likely cause: shared state, ordering, time or timeouts, ports, randomness, goroutine or async leaks. Say "unknown" when you cannot tell.
5. Write the result as your final answer: a table of test, failure rate, cause, and a suggested fix. Save a one-line memory per confirmed flaky test with `memory_save` so later sessions do not mistake it for a regression.

Do not change any file. If nothing was flaky, report how many runs you did and that they all agreed.
