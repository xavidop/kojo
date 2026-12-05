package factory_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
)

func TestDescribeMergePolicy(t *testing.T) {
	before := config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(2 * time.Hour)}
	before.ApplyDefaults()
	after := before
	after.ApprovalTimeout = config.Duration(45 * time.Minute)
	after.Risk.LowBelow = 0.2
	assert.Equal(t, "-approval_timeout: 2h\n+approval_timeout: 45m\n-risk.low_below: 0.3\n+risk.low_below: 0.2\n",
		factory.DescribeMergePolicy(before, after))

	after = before
	after.Risk.SensitivePaths = []string{"a/**", "b"}
	assert.Contains(t, factory.DescribeMergePolicy(before, after), "+risk.sensitive_paths: [a/**, b]\n")
	assert.Empty(t, factory.DescribeMergePolicy(before, before))
}

func TestDescribeSchedules(t *testing.T) {
	nightly := config.Schedule{Name: "nightly", Cron: "0 3 * * *", Skill: "flaky-test-hunt"}
	before := config.Schedules{Schedules: []config.Schedule{
		nightly,
		{Name: "weekly", Cron: "@weekly", Skill: "dependency-review"},
	}}
	after := config.Schedules{Schedules: []config.Schedule{
		nightly,
		{Name: "weekly", Cron: "@daily", Skill: "dependency-review"},
		{Name: "digest", Cron: "0 8 * * 1-5", Skill: "daily-digest"},
	}}
	assert.Equal(t, ""+
		"+- name: digest\n"+
		"+  cron: 0 8 * * 1-5\n"+
		"+  skill: daily-digest\n"+
		"-- name: weekly\n"+
		"-  cron: '@weekly'\n"+
		"-  skill: dependency-review\n"+
		"+- name: weekly\n"+
		"+  cron: '@daily'\n"+
		"+  skill: dependency-review\n",
		factory.DescribeSchedules(before, after))
	assert.Equal(t, "-- name: nightly\n-  cron: 0 3 * * *\n-  skill: flaky-test-hunt\n",
		factory.DescribeSchedules(config.Schedules{Schedules: []config.Schedule{nightly}}, config.Schedules{}))
}
