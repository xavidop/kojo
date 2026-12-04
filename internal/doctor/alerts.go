package doctor

import (
	"context"
	"slices"

	"github.com/xavidop/kojo/internal/config"
)

// checkAlerts checks each source of production alerts: its token reads the
// organization, and an enabled repository takes its alerts, without which
// every alert starts nothing.
func checkAlerts(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	for _, name := range sortedKeys(d.Alerts) {
		check := "alerts " + name
		if err := d.Alerts[name].Check(ctx); err != nil {
			add(check, Fail, "%v", err)
			continue
		}
		if d.Config == nil {
			add(check, OK, "the token works")
			continue
		}
		var repos int
		for _, r := range d.Config.Snapshot("").Repos.Repos {
			if r.Enabled && slices.ContainsFunc(r.Alerts, func(s config.AlertSource) bool { return s.Source == name }) {
				repos++
			}
		}
		if repos == 0 {
			add(check, Warn, "the token works, but no enabled repository takes its alerts: map a project in the repos object (alerts)")
			continue
		}
		add(check, OK, "the token works; %d enabled repositories take its alerts", repos)
	}
}
