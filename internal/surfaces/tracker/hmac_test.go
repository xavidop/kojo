package tracker_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// Atlassian's example of a webhook signature: secret "It's a Secret to
// Everybody", payload "Hello World!", method sha256.
func TestValidHMACAgainstAtlassiansExample(t *testing.T) {
	const want = "a4771c39fbe90f317c7824e83ddef3caae9cb3d976c214ace1f2937e133263c9"
	body := []byte("Hello World!")
	assert.Equal(t, want, tracker.SignHMAC("It's a Secret to Everybody", body))
	assert.True(t, tracker.ValidHMAC("It's a Secret to Everybody", body, want))
	assert.True(t, tracker.ValidHMAC("It's a Secret to Everybody", body, "A4771C39FBE90F317C7824E83DDEF3CAAE9CB3D976C214ACE1F2937E133263C9"))
	assert.False(t, tracker.ValidHMAC("It's a Secret to Everybody", []byte("Hello World?"), want))
	assert.False(t, tracker.ValidHMAC("another secret", body, want))
	assert.False(t, tracker.ValidHMAC("", body, tracker.SignHMAC("", body)), "an empty secret verifies nothing")
	assert.False(t, tracker.ValidHMAC("It's a Secret to Everybody", body, "not hex"))
	assert.False(t, tracker.ValidHMAC("It's a Secret to Everybody", body, ""))
}
