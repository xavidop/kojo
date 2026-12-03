package store

// Provenance links each block of a session's changed lines to the step of
// the session that wrote it. It is computed in the sandbox from snapshots
// the core records after each tool call that can change the workspace, and
// is an aid for review: it says which step last wrote a line, as the
// session's own sandbox reported it.
type Provenance struct {
	// Missing says why provenance could not be computed. The session's
	// change is published either way.
	Missing string `json:"missing,omitempty"`
	// Repos has one entry per repository that changed: the session's own
	// first, then its linked repositories.
	Repos []RepoProvenance `json:"repos,omitempty"`
	// Steps describes the steps the blocks name, by step ID.
	Steps map[string]ProvenanceStep `json:"steps,omitempty"`
	// Truncated is set when there were more blocks than are kept; the
	// files past the limit have no blocks.
	Truncated bool `json:"truncated,omitempty"`
}

// RepoProvenance is the provenance of one repository's change.
type RepoProvenance struct {
	// Repo is forge/owner/name; empty for a session without a forge.
	Repo string `json:"repo,omitempty"`
	// Dir is where the repository is in the workspace: empty for the
	// session's own, .kojo/linked/<name> for a linked one. The session's
	// diff names a linked repository's files with this prefix.
	Dir string `json:"dir,omitempty"`
	// Missing says why this repository has no provenance.
	Missing string           `json:"missing,omitempty"`
	Files   []FileProvenance `json:"files,omitempty"`
}

// FileProvenance is the provenance of one changed file.
type FileProvenance struct {
	// Path is relative to its repository.
	Path string `json:"path"`
	// Status is A (added), M (modified) or D (deleted).
	Status string `json:"status"`
	// Added are blocks of lines of the new version, by line number in it.
	Added []LineBlock `json:"added,omitempty"`
	// Removed are blocks of lines of the old version that were removed, by
	// line number in the old version.
	Removed []LineBlock `json:"removed,omitempty"`
	// Last is the step whose snapshot last changed the file. It is what a
	// file without line blocks (binary, or a mode change) is attributed to.
	Last string `json:"last,omitempty"`
}

// LineBlock is a run of consecutive lines one step wrote, or removed.
type LineBlock struct {
	Start int `json:"start"`
	// End is the last line of the block, inclusive.
	End int `json:"end"`
	// Step is the step's ID; empty when no recorded tool call wrote the
	// lines (a kit's setup, a check of the goal critic).
	Step string `json:"step,omitempty"`
}

// ProvenanceStep is what a provenance block says about its step.
type ProvenanceStep struct {
	// Seq is the step's number in the session's replay.
	Seq int `json:"seq"`
	// Tool is the tool call: write_file, edit_file or exec.
	Tool string `json:"tool"`
	// Skill is the skill whose subagent made the call.
	Skill string `json:"skill,omitempty"`
	// Intent is a short line on why: the purpose the call gave, the
	// model's own text with the call, or what the call did. Plain text,
	// bounded.
	Intent string `json:"intent,omitempty"`
}
