# mirror

A read-only copy of the package registry, refreshed every night by the
`mirror-sync` job. Do not edit it: the next sync overwrites it.

- `<package>/<version>/<package>.sh`: every published version.
- `<package>/CHANGELOG.md`: the release notes.
- `advisories`: the registry's security advisories.
