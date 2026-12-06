package mcpclient

// Canned is the answer an eval fixture gives a tool in place of its
// server, so a dry run never reaches a real one. It lives here so the eval
// package and the core share it without importing each other.
type Canned struct {
	// Text is the tool's result.
	Text string `yaml:"text" json:"text"`
	// Error makes the answer a failed call, with Text as its message.
	Error bool `yaml:"error,omitempty" json:"error,omitempty"`
}
