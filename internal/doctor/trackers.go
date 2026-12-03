package doctor

import (
	"context"
	"slices"

	"github.com/xavidop/kojo/internal/config"
)

// checkTrackers checks each issue tracker: its credentials work (and, on
// Asana, a webhook secret is configured), and an enabled repository takes
// its tickets, without which every ticket is answered that it maps to none.
func checkTrackers(ctx context.Context, d Deps, add func(name, status, format string, a ...any)) {
	for _, name := range sortedKeys(d.Trackers) {
		if err := d.Trackers[name].Check(ctx); err != nil {
			add("tracker "+name, Fail, "%v", err)
			continue
		}
		if d.Config == nil {
			add("tracker "+name, OK, "credentials work")
			continue
		}
		var repos int
		for _, r := range d.Config.Snapshot("").Repos.Repos {
			if r.Enabled && slices.ContainsFunc(r.Tickets, func(s config.TicketSource) bool { return s.Tracker == name }) {
				repos++
			}
		}
		if repos == 0 {
			add("tracker "+name, Warn, "credentials work, but no enabled repository takes its tickets: map a team or project in the repos object (tickets)")
			continue
		}
		add("tracker "+name, OK, "credentials work; %d enabled repositories take its tickets", repos)
	}
}
