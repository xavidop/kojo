// Package version holds the build's version, set by the linker at release
// time (see .goreleaser.yaml).
package version

// Version, Commit and Date are overwritten with -ldflags -X.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
)

// String is the one-line version.
func String() string { return Version + " (" + Commit + ", " + Date + ")" }
