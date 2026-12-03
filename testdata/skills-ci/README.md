# skills-ci

A repository with skills of its own, for the GitHub Action at the root of
this repository (`action.yml`). The workflow `.github/workflows/skills-ci.yml`
runs the action on it, and `go test ./internal/eval/ -run TestRepositorySkillEvals`
replays the same evals in-process.

- `.factory/skills/changelog-entry/` is a skill: it adds an entry to a
  CHANGELOG.md.
- `.factory/evals/changelog-entry/<case>/` are its eval cases, in the layout of
  `evals/fixtures/`.
- `.factory/recordings/changelog-entry.yaml` are the model answers the evals
  replay, so they need no model key.
- `.factory/skills/invalid-example/` does not validate (its SKILL.md has no
  description), so the workflow can check that the action fails on it.
