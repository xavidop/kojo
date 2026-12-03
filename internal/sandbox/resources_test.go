package sandbox

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResourcesCapped(t *testing.T) {
	kit := Resources{CPU: "8", Memory: "16Gi", Disk: "40Gi"}

	got, lowered, err := kit.Capped(Resources{CPU: "1", Memory: "2Gi", Disk: "10Gi"})
	require.NoError(t, err)
	assert.Equal(t, Resources{CPU: "1", Memory: "2Gi", Disk: "10Gi"}, got)
	assert.Equal(t, []string{"cpu 8 -> 1", "memory 16Gi -> 2Gi", "disk 40Gi -> 10Gi"}, lowered)

	// Quantities are compared, not strings: 1500m is less than 2, and 2048Mi
	// is 2Gi.
	got, lowered, err = Resources{CPU: "1500m", Memory: "2048Mi"}.Capped(Resources{CPU: "2", Memory: "2Gi"})
	require.NoError(t, err)
	assert.Equal(t, Resources{CPU: "1500m", Memory: "2048Mi"}, got, "a kit that asks for no more than the cap is unchanged")
	assert.Empty(t, lowered)

	// A quantity the cap leaves empty is not bounded, and one the kit does not
	// ask for is not added.
	got, lowered, err = kit.Capped(Resources{CPU: "4"})
	require.NoError(t, err)
	assert.Equal(t, Resources{CPU: "4", Memory: "16Gi", Disk: "40Gi"}, got)
	assert.Equal(t, []string{"cpu 8 -> 4"}, lowered)
	got, lowered, err = Resources{}.Capped(Resources{CPU: "1", Memory: "2Gi", Disk: "10Gi"})
	require.NoError(t, err)
	assert.Equal(t, Resources{}, got)
	assert.Empty(t, lowered)

	// No cap: nothing is parsed, so a bad kit quantity is left for the driver
	// to report in its own words.
	got, _, err = Resources{CPU: "lots"}.Capped(Resources{})
	require.NoError(t, err)
	assert.Equal(t, "lots", got.CPU)

	_, _, err = Resources{CPU: "lots"}.Capped(Resources{CPU: "1"})
	require.ErrorContains(t, err, `resources.cpu: "lots"`)
	_, _, err = Resources{Memory: "1Gi"}.Capped(Resources{Memory: "much"})
	require.ErrorContains(t, err, `resources.memory: limit "much"`)
}

func TestCapQuantity(t *testing.T) {
	for _, tt := range []struct {
		want, limit, got string
		lowered          bool
	}{
		{"4", "1", "1", true},
		{"1", "4", "1", false},
		{"4", "4", "4", false},
		{"500m", "1", "500m", false},
		{"1.5", "1500m", "1.5", false},
		{"8Gi", "7.6Gi", "7.6Gi", true},
		{"", "1", "", false},
		{"4", "", "4", false},
	} {
		got, lowered, err := CapQuantity(tt.want, tt.limit)
		require.NoError(t, err, "%s/%s", tt.want, tt.limit)
		assert.Equal(t, tt.got, got, "%s/%s", tt.want, tt.limit)
		assert.Equal(t, tt.lowered, lowered, "%s/%s", tt.want, tt.limit)
	}
}

func TestResourcesValidate(t *testing.T) {
	require.NoError(t, Resources{}.Validate())
	require.NoError(t, Resources{CPU: "500m", Memory: "2Gi", Disk: "20Gi"}.Validate())
	for _, tt := range []struct {
		r    Resources
		want string
	}{
		{Resources{CPU: "many"}, `cpu "many"`},
		{Resources{Memory: "8 gigs"}, `memory "8 gigs"`},
		{Resources{Disk: "big"}, `disk "big"`},
		{Resources{CPU: "0"}, `cpu "0": must be more than zero`},
		{Resources{Memory: "-1Gi"}, `memory "-1Gi": must be more than zero`},
	} {
		assert.ErrorContains(t, tt.r.Validate(), tt.want)
	}
}

func TestResourcesDescribe(t *testing.T) {
	assert.Equal(t, "cpu 4, memory 8Gi", Resources{CPU: "4", Memory: "8Gi", Disk: "40Gi"}.Describe())
	assert.Equal(t, "cpu 4", Resources{CPU: "4"}.Describe())
	assert.Equal(t, "memory 8Gi", Resources{Memory: "8Gi"}.Describe())
	assert.Equal(t, "no cpu or memory request", Resources{Disk: "1Gi"}.Describe())
}
