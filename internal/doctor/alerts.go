package doctor

import (
	"context"
	"slices"

	"github.com/xavidop/kojo/internal/config"
)

// checkAlerts checks each source of production alerts: its credentials work
// (Sentry's token reads the organization; Datadog's API key is valid and
// its application key can read Error Tracking), and an enabled repository
// takes its alerts, without which every alert starts nothing.
func checkAlerts(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	for _, name := range sortedKeys(d.Alerts) {
		check := "alerts " + name
		if err := d.Alerts[name].Check(ctx); err != nil {
			add(check, Fail, "%v", err)
			continue
		}
		works := "the token works"
		if name == config.AlertDatadog {
			works = "the keys work"
		}
		if d.Config == nil {
			add(check, OK, "%s", works)
			continue
		}
		var repos int
		for _, r := range d.Config.Snapshot("").Repos.Repos {
			if r.Enabled && slices.ContainsFunc(r.Alerts, func(s config.AlertSource) bool { return s.Source == name }) {
				repos++
			}
		}
		if repos == 0 {
			add(check, Warn, "%s, but no enabled repository takes its alerts: map a %s in the repos object (alerts)", works, mapped(name))
			continue
		}
		add(check, OK, "%s; %d enabled repositories take its alerts", works, repos)
	}
}

// mapped is what a repos entry of a source names.
func mapped(source string) string {
	if source == config.AlertDatadog {
		return "service"
	}
	return "project"
}
