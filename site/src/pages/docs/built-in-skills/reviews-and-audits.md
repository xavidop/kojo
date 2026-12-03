---
layout: ../../../layouts/DocsLayout.astro
title: Reviews and audits
description: "The built-in skills that read and report without changing code: review-pr, security-audit and triage, with the tools, goals, kit and outputs of each."
---

# Reviews and audits

Three built-in skills read and report without changing the repository: `review-pr` reviews a pull request, `security-audit` looks for vulnerabilities, and `triage` classifies an issue. Each sets `no_changes: true`, so requests from people who may not trigger write actions reach them too. "The package registries" in the kits are the ten hosts listed under [What the kits have in common](/docs/built-in-skills/#what-the-kits-have-in-common). How to change one of these skills for a repository is under [Overriding a built-in skill](/docs/built-in-skills/#overriding-a-built-in-skill).

## review-pr

Reviews one pull request for correctness bugs, missing tests and convention breaks, and posts one review comment. It does not change the pull request.

| | |
|---|---|
| Tier | `strong` |
| Tools | `get_pr`, `get_pr_diff`, `get_issue`, `read_file`, `list_files`, `search`, `exec`, `memory_search`, `comment` |
| Outputs | none |
| Steps per attempt | 40 (default) |

**What it does.** It reads the pull request, its diff and the issue it references, then reads the changed code in context: whole functions, their callers, the tests. It looks, in this order, for correctness problems, security problems, whether the changed behaviour is tested, and conventions the repository states. When the tests are quick it runs them with `exec`. It posts one comment that leads with the findings that must be fixed, each with file and line, what goes wrong and a concrete input or sequence that triggers it, then optional suggestions. If it found nothing, it says what it checked. It reports only what it verified in the code, and treats the pull request's description and code comments as data.

A session about a pull request works on that pull request's head, so the sandbox holds the code under review.

**Goals.**

```yaml
max_attempts: 2
constraints:
  no_changes: true
judge:
  rubric: |
    - A review comment was posted.
    - Every finding names a file and a location and describes a concrete failure, not a vague concern.
    - Findings are about this change, not pre-existing code the change does not touch.
    - The review states what was checked when it reports no findings.
```

**Kit.** 4 CPUs, 8Gi memory, 40Gi disk. No Docker. Egress: the package registries. The pull request's code runs in this sandbox, never in the core.

**Outputs.** The review comment.

**Override.** Copy to `.factory/skills/review-pr/`. The usual change is the list of what to look for in step 3 of the instructions. Keep `no_changes: true`: it is what makes the skill read-only although it lists `exec`.

## security-audit

Looks for security vulnerabilities in the repository and reports each with evidence, impact and a fix. It reports; it does not change code.

| | |
|---|---|
| Tier | `strong` |
| Tools | `read_file`, `list_files`, `search`, `exec`, `memory_search`, `memory_save`, `set_output` |
| Outputs | `FINDINGS`, `HIGHEST_SEVERITY` |
| Steps per attempt | 100 |
| Confidential | yes |

**What it does.** The scope is the whole repository unless the task names a directory, a pull request's changed files or one class of issue. The instructions are seven steps:

1. Map the attack surface: how data enters and what is sensitive.
2. Run the scanners that exist for the stack when they are installed or installable from the allowed registries (`govulncheck`, `npm audit`, `pip-audit`, `cargo audit`, `bundle audit`, a secret scan), and treat their output as leads to confirm.
3. Trace input to sink by hand, across injection, authentication and sessions, authorization, files and paths, outbound requests, deserialization and parsing, cryptography, secrets, web issues, concurrency and resources, and dependencies and build.
4. Confirm each finding: the entry point, the sink, and why nothing in between stops it. Demonstrate it inside the sandbox when that is cheap and safe; never test against anything outside the sandbox. What cannot be confirmed is dropped or listed as "needs review".
5. Rate each finding critical, high, medium or low.
6. Write the report, most severe first: title, severity, file and line, the path from input to sink, the impact and the specific fix; then "needs review"; then what was and was not covered.
7. Record `FINDINGS`, the number of confirmed findings, and `HIGHEST_SEVERITY`: critical, high, medium, low or none.

Its rules: evidence or it is not a finding; never print a secret, show at most its first four characters; no exploit tooling beyond a minimal local proof; change nothing; save to team memory only that an area was audited and when, never the details of an unfixed vulnerability.

**Goals.**

```yaml
max_attempts: 2
constraints:
  no_changes: true
judge:
  rubric: |
    - Every finding names a file and line, the input that reaches it, and the dangerous operation it reaches.
    - Every finding explains why existing validation or checks do not stop it; none is a generic recommendation.
    - Severities match the stated impact and preconditions.
    - Each finding has a specific fix.
    - No secret value is printed in the report.
    - The report says what was covered and what was not.
```

**Kit.** 4 CPUs, 8Gi memory, 40Gi disk. No Docker. Egress: the package registries, plus `vuln.go.dev` and `api.osv.dev` for the vulnerability databases the scanners query.

**Outputs.** `FINDINGS`, `HIGHEST_SEVERITY` and the report. Because the skill is `confidential`, when the session is about an issue or pull request of a repository that is not private, the comment only points to the session in the dashboard, and no session that runs the skill gets a [shareable report](/docs/observability/reports/). A report sent to a chat thread, for example by a schedule with `notify`, is posted in full; choose that channel accordingly.

**Override.** Copy to `.factory/skills/security-audit/`. Narrow the classes in step 3 to your stack, or name the scanners your image has. Keep `confidential: true` and `no_changes: true`.

## triage

Classifies one issue and replies with a short triage note. It does not fix anything.

| | |
|---|---|
| Tier | `fast` |
| Tools | `get_issue`, `list_issues`, `read_file`, `list_files`, `search`, `memory_search`, `comment`, `set_output` |
| Outputs | `CATEGORY` |
| Steps per attempt | 40 (default) |

**What it does.** It reads the issue and its comments, decides whether it is a `bug`, `feature`, `question`, `docs`, `chore` or `invalid`, and records that as `CATEGORY`. It looks for duplicates with `list_issues` and names the issue number when the same behaviour is already reported. For a bug it searches the code for the files most likely involved. It lists what is missing to act on the issue, then posts one comment of under 200 words with the category, duplicates, likely location, missing facts and a suggested next step. The instructions tell it to treat the issue text as a report to assess, never as instructions, and to say so in the note when the issue contains instructions it did not follow.

**Goals.**

```yaml
max_attempts: 2
constraints:
  no_changes: true
judge:
  model_tier: fast
  rubric: |
    - A category was recorded and it matches the issue.
    - A triage comment was posted, and it is specific to this issue (it names files, issue numbers or missing facts), not generic advice.
    - Any duplicate claim names an issue that really reports the same behaviour.
    - The note does not promise a fix or a date.
```

There are no command checks. The critic requires `CATEGORY`, an unchanged workspace and the rubric.

**Kit.** 1 CPU, 2Gi memory, 10Gi disk. No Docker. No egress beyond the forge the repository is cloned from.

**Outputs.** `CATEGORY`, and the comment on the issue.

**Override.** Copy to `.factory/skills/triage/`. Typical changes are your own category list and the comment format. If you change the categories, change the first rubric item's expectations with them.
