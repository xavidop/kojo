<!-- Thanks for contributing to kōjō! Please fill this out so reviewers have context. -->

## Summary

<!-- What does this change do, and why is it needed? Link any related issue. -->

Closes #

## Type of change

- [ ] feat (non-breaking)
- [ ] fix (non-breaking)
- [ ] Breaking change (`kojo.yaml` keys, `.factory/` files, CLI, API or the database schema)
- [ ] New or changed skill
- [ ] Sandbox driver, egress proxy or anything else on the trust boundary
- [ ] docs
- [ ] ci / release / tooling

## Checklist

- [ ] Every commit is signed off (`git commit -s`): the [DCO](https://developercertificate.org/) is how you certify you may contribute this change. There is no CLA.
- [ ] `make all` passes
- [ ] New or changed behaviour is covered by tests
- [ ] README and `site/src/pages/docs/` are updated (the claim checks fail otherwise)
- [ ] `make schema` was run if a struct of `kojo.yaml` or of a `.factory/` file changed
- [ ] A database change is a new migration; no released migration is edited
- [ ] No secret, API key or token appears in code, fixtures, recordings, logs or artifacts

## Trust boundary

<!-- Delete this section if the change does not touch a sandbox driver, kojo-proxy, credentials, forge writes or what triggers a session. -->

- [ ] No credential reaches a sandbox: not in its environment, its files, its command lines or its logs
- [ ] Sandbox egress still goes through kojo-proxy only, and the driver's `Health` still tells the truth about it
- [ ] Pushes and forge API calls are still made by the core, never from inside a sandbox
- [ ] Issue, pull request and chat text is still treated as data, and only the configured people can trigger a write
- [ ] `make conformance` passes for every driver I could run (say which: fake / docker / k8s / sbx)

## New or changed skill

- [ ] `SKILL.md`, `goals.yaml` and `kit.yaml` validate (`kojo skills validate`)
- [ ] The kit's egress allowlist and credentials are the least the skill needs
- [ ] `kojo eval <skill>` was run, and the result is in this description
- [ ] Recordings were re-recorded if a prompt changed (`make record`)

## Notes for reviewers

<!-- Anything else worth calling out. -->
