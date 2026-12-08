package core_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/report"
)

// A shareable report takes a step under a CLI's run for kōjō's only when
// the bridge can have offered its tool (final review F20, ruling R41). The
// report does not import the core, so it keeps its own list of the tools
// the bridge never offers: the two are the same list.
func TestTheReportKnowsTheToolsTheBridgeNeverOffers(t *testing.T) {
	assert.NotEmpty(t, core.CLITools)
	assert.ElementsMatch(t, core.CLITools, report.CLIOwnTools())
}
