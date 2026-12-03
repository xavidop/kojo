package core

import "time"

// SetClock sets the time the engine measures approval deadlines and sandbox
// creation times in.
func (e *Engine) SetClock(now func() time.Time) { e.clock = now }

// SandboxMargin is how long before its sandbox expires the question to open
// a pull request closes.
const SandboxMargin = sandboxMargin
