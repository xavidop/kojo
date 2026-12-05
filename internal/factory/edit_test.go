package factory_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/factory"
	"github.com/xavidop/kojo/internal/skills"
)

// synced is the merge policy a factory.yaml makes once SyncRepo has read it.
func synced(t *testing.T, src string) config.MergePolicy {
	t.Helper()
	f, err := skills.ParseFactory([]byte(src))
	require.NoError(t, err)
	require.NotNil(t, f.MergePolicy, "the file has a merge policy")
	return skills.SyncedMergePolicy(*f.MergePolicy, "write")
}

// edit applies change to the policy src makes, edits src to it, and checks
// the result parses back to the same policy.
func edit(t *testing.T, src string, change func(*config.MergePolicy)) string {
	t.Helper()
	base := synced(t, src)
	want := base
	want.Risk.SensitivePaths = append([]string(nil), base.Risk.SensitivePaths...)
	change(&want)
	want = skills.SyncedMergePolicy(want, "write")
	out, err := factory.EditMergePolicy([]byte(src), base, want)
	require.NoError(t, err)
	assert.Equal(t, want, synced(t, string(out)), "the edited file parses back to the proposal")
	return string(out)
}

func TestEditMergePolicyAddsOneKey(t *testing.T) {
	src := "# How far kōjō goes on its own in the API.\n# Reviewed by the platform team.\n\nmerge_policy:\n  mode: ask   # people want to look first\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.ApprovalTimeout = config.Duration(45 * time.Minute) })
	assert.Equal(t, src+"  approval_timeout: 45m\n", out)
}

func TestEditMergePolicyReplacesAValueKeepingItsComment(t *testing.T) {
	src := "merge_policy:\n  mode: ask   # first\n  merge_method: rebase\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Mode = config.MergeDraftOnly })
	assert.Equal(t, "merge_policy:\n  mode: draft_only   # first\n  merge_method: rebase\n", out)
}

func TestEditMergePolicyRiskSubKey(t *testing.T) {
	src := "merge_policy:\n    mode: ask\n    risk:\n        low_below: 0.2\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Risk.HighAbove = 0.7 })
	assert.Equal(t, src+"        high_above: 0.7\n", out)
	assert.NotContains(t, out, "sensitive_paths")
}

func TestEditMergePolicyWritesNoDefaults(t *testing.T) {
	src := "merge_policy:\n  mode: ask\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Mode = config.MergeAuto })
	assert.Equal(t, "merge_policy:\n  mode: auto_merge\n", out, "built-in sensitive paths are not frozen into the file")
}

func TestEditMergePolicyNewRiskBlock(t *testing.T) {
	src := "merge_policy:\n  mode: ask\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Risk.SensitivePaths = []string{"**/migrations/**", ".github/**"} })
	assert.True(t, strings.HasSuffix(out, "  risk:\n    sensitive_paths:\n      - '**/migrations/**'\n      - .github/**\n"), out)
}

func TestEditMergePolicyReplacesABlockValue(t *testing.T) {
	src := "merge_policy:\n  mode: ask\n  risk:\n    sensitive_paths:\n      - infra/**\n    low_below: 0.2 # careful\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Risk.SensitivePaths = []string{"infra/**", "db/**"} })
	assert.Equal(t, "merge_policy:\n  mode: ask\n  risk:\n    sensitive_paths:\n      - infra/**\n      - db/**\n    low_below: 0.2 # careful\n", out)
}

func TestEditKeepsHandFormatting(t *testing.T) {
	timeout := func(mp *config.MergePolicy) { mp.ApprovalTimeout = config.Duration(45 * time.Minute) }
	for _, tc := range []struct{ name, src, want string }{
		{"flow", "# x\n\nmerge_policy: {mode: ask} # inline\n", "# x\n\nmerge_policy: {mode: ask, approval_timeout: 45m} # inline\n"},
		{"crlf and no final newline", "merge_policy:\r\n  mode: ask", "merge_policy:\r\n  mode: ask\r\n  approval_timeout: 45m"},
		{"blank lines, padded comments, four-space indent",
			"# Settings.\n\n\nmerge_policy:     # ours\n\n    mode: ask        # look first\n\n    #   a note\n    merge_method: rebase\n\n# end\n",
			"# Settings.\n\n\nmerge_policy:     # ours\n\n    mode: ask        # look first\n\n    #   a note\n    merge_method: rebase\n    approval_timeout: 45m\n\n# end\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, edit(t, tc.src, timeout))
		})
	}
}

func TestEditMergePolicyNestedAndTopLevelAtTheSameEnd(t *testing.T) {
	src := "merge_policy:\n  mode: ask\n  risk:\n    low_below: 0.2\n"
	out := edit(t, src, func(mp *config.MergePolicy) {
		mp.ApprovalTimeout = config.Duration(90 * time.Minute)
		mp.Risk.HighAbove = 0.7
	})
	assert.Equal(t, "merge_policy:\n  mode: ask\n  risk:\n    low_below: 0.2\n    high_above: 0.7\n  approval_timeout: 1h30m\n", out)
}

func TestEditMergePolicyNestedFlow(t *testing.T) {
	src := "merge_policy: {mode: ask, risk: {low_below: 0.2}}   # tight\n"
	out := edit(t, src, func(mp *config.MergePolicy) { mp.Risk.HighAbove = 0.7 })
	assert.Equal(t, "merge_policy: {mode: ask, risk: {low_below: 0.2, high_above: 0.7}}   # tight\n", out)

	src = "merge_policy:\n  mode: \"ask\" # quoted # twice\n  risk: {low_below: 0.2}\n"
	out = edit(t, src, func(mp *config.MergePolicy) {
		mp.Mode = config.MergeAuto
		mp.Risk.Classifier = true
	})
	assert.Equal(t, "merge_policy:\n  mode: auto_merge # quoted # twice\n  risk: {low_below: 0.2, classifier: true}\n", out)
}

func TestEditMergePolicyRefusesAnUnknownShape(t *testing.T) {
	mp := config.MergePolicy{Mode: config.MergeAsk}
	_, err := factory.EditMergePolicy([]byte("- a\n"), mp, mp)
	require.Error(t, err)
}

func TestRemoveMergePolicyKeepsComments(t *testing.T) {
	out, err := factory.RemoveMergePolicy([]byte("# Settings for kōjō.\n\nmerge_policy:\n  mode: ask\n"))
	require.NoError(t, err)
	assert.Equal(t, "# Settings for kōjō.\n\n", string(out))
	f, err := skills.ParseFactory(out)
	require.NoError(t, err)
	assert.Nil(t, f.MergePolicy)
}

func TestAddMergePolicy(t *testing.T) {
	mp := config.MergePolicy{Mode: config.MergeAsk, ApprovalTimeout: config.Duration(30 * time.Minute), TriggerPermission: "admin"}
	for _, src := range []string{"", "# kōjō settings live here.\n", "merge_policy:\n", "{}\n"} {
		t.Run(src, func(t *testing.T) {
			out, err := factory.AddMergePolicy([]byte(src), mp)
			require.NoError(t, err)
			assert.Contains(t, string(out), "merge_policy:\n  mode: ask\n")
			assert.Contains(t, string(out), "approval_timeout: 30m\n")
			assert.NotContains(t, string(out), "trigger_permission")
			if strings.HasPrefix(src, "#") {
				assert.True(t, strings.HasPrefix(string(out), src), "the comment is kept")
			}
			f, err := skills.ParseFactory(out)
			require.NoError(t, err)
			require.NotNil(t, f.MergePolicy)
			assert.Equal(t, config.MergeAsk, f.MergePolicy.Mode)
		})
	}
}

func parseSchedules(t *testing.T, b []byte) config.Schedules {
	t.Helper()
	s, err := skills.ParseSchedules(b)
	require.NoError(t, err)
	return *s
}

func TestEditSchedulesKeepsUnchangedItems(t *testing.T) {
	src := "# Nightly jobs for the API.\nschedules:\n# the flaky hunt\n- name: nightly # keep\n  cron: \"0 3 * * *\"\n  skill: flaky-test-hunt\n\n- name: weekly\n  cron: '@weekly'\n  skill: dependency-review\n"
	want := config.Schedules{Schedules: []config.Schedule{
		{Name: "nightly", Cron: "0 3 * * *", Skill: "flaky-test-hunt"},
		{Name: "weekly", Cron: "@daily", Skill: "dependency-review"},
		{Name: "digest", Cron: "0 8 * * 1-5", Skill: "daily-digest"},
	}}
	out, err := factory.EditSchedules([]byte(src), want)
	require.NoError(t, err)
	first7 := strings.Join(strings.SplitAfter(src, "\n")[:7], "")
	assert.True(t, strings.HasPrefix(string(out), first7), string(out))
	assert.Contains(t, string(out), "- name: digest")
	assert.Equal(t, want, parseSchedules(t, out))
}

func TestEditSchedulesKeepsACommentAboveAChangedItem(t *testing.T) {
	src := "- name: nightly\n  cron: \"0 3 * * *\"\n  skill: flaky-test-hunt\n# weekly is for deps\n- name: weekly\n  cron: '@weekly'\n  skill: dependency-review\n"
	want := config.Schedules{Schedules: []config.Schedule{
		{Name: "nightly", Cron: "0 3 * * *", Skill: "flaky-test-hunt"},
		{Name: "weekly", Cron: "@daily", Skill: "dependency-review"},
	}}
	out, err := factory.EditSchedules([]byte(src), want)
	require.NoError(t, err)
	assert.Equal(t, "- name: nightly\n  cron: \"0 3 * * *\"\n  skill: flaky-test-hunt\n# weekly is for deps\n- name: weekly\n  cron: '@daily'\n  skill: dependency-review\n", string(out))
}

func TestEditSchedulesBareListAndRemoval(t *testing.T) {
	src := "# Jobs.\n- name: nightly\n  cron: \"0 3 * * *\"\n  skill: flaky-test-hunt\n- name: weekly\n  cron: '@weekly'\n  skill: dependency-review\n"
	want := config.Schedules{Schedules: []config.Schedule{{Name: "weekly", Cron: "@weekly", Skill: "dependency-review"}}}
	out, err := factory.EditSchedules([]byte(src), want)
	require.NoError(t, err)
	assert.Equal(t, "# Jobs.\n- name: weekly\n  cron: '@weekly'\n  skill: dependency-review\n", string(out))
	assert.Equal(t, want, parseSchedules(t, out))
}

func TestEditSchedulesEmpty(t *testing.T) {
	out, err := factory.EditSchedules([]byte("# Jobs.\nschedules:\n  - name: nightly\n    cron: \"0 3 * * *\"\n    skill: flaky-test-hunt\n"), config.Schedules{})
	require.NoError(t, err)
	assert.Equal(t, "# Jobs.\nschedules: []\n", string(out))
	assert.Empty(t, parseSchedules(t, out).Schedules)

	out, err = factory.EditSchedules([]byte("# Jobs.\n- name: nightly\n  cron: \"0 3 * * *\"\n  skill: flaky-test-hunt\n"), config.Schedules{})
	require.NoError(t, err)
	assert.Equal(t, "# Jobs.\n[]\n", string(out))
	assert.Empty(t, parseSchedules(t, out).Schedules)
}

func TestEditSchedulesFromAnEmptyList(t *testing.T) {
	want := config.Schedules{Schedules: []config.Schedule{{Name: "nightly", Cron: "0 3 * * *", Skill: "flaky-test-hunt"}}}
	for _, src := range []string{"schedules: [] # none yet\n", "# none yet\n", "[]\n", "schedules:\n"} {
		t.Run(src, func(t *testing.T) {
			out, err := factory.EditSchedules([]byte(src), want)
			require.NoError(t, err)
			assert.Equal(t, want, parseSchedules(t, out))
			assert.Contains(t, string(out), "- name: nightly\n")
		})
	}
}
