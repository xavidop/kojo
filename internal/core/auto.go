package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/surfaces/forge"
)

// submitAuto starts one session per skill of an automatic trigger
// (repos.<id>.auto.<event>). The first keeps the delivery's dedupe key and
// each later one gets "<key>:<skill>", so a redelivery starts none of them
// and a duplicate of one does not stop the others.
func (e *Engine) submitAuto(ctx context.Context, req store.Request, list config.SkillList) error {
	var errs []error
	dups := 0
	for i, skill := range list {
		r := req
		r.Skill = skill
		if i > 0 && r.DedupeKey != "" {
			r.DedupeKey += ":" + skill
		}
		_, err := e.Submit(ctx, r)
		switch {
		case errors.Is(err, store.ErrDuplicate):
			dups++
		case err != nil:
			errs = append(errs, fmt.Errorf("skill %s: %w", skill, err))
		}
	}
	if dups == len(list) {
		return fmt.Errorf("%w: delivery was already handled", ErrRejected)
	}
	return errors.Join(errs...)
}

// ownAccount reports whether actor is kōjō's own account on the forge. The
// adapters already drop most of the bot's own events; this is the core's
// own guard for the ones that must never start work.
func ownAccount(ctx context.Context, f forge.Forge, actor string) (bool, error) {
	if actor == "" {
		return false, nil
	}
	bot, err := f.BotLogin(ctx)
	if err != nil {
		return false, fmt.Errorf("read the bot account of %s: %w", f.Name(), err)
	}
	return strings.EqualFold(actor, bot), nil
}
