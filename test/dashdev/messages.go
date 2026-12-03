package main

import (
	"context"
	"time"

	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
)

// seedMessages gives the running demo session what people told it while it
// worked: one message its subagent read, one the orchestrator read, and one
// waiting for the next step.
func seedMessages(ctx context.Context, st store.Store, ses *store.Session, start time.Time) error {
	mem, _ := st.(*memory.Store)
	clock := func(t time.Time) {
		if mem != nil {
			mem.SetClock(func() time.Time { return t })
		}
	}
	defer func() {
		if mem != nil {
			mem.SetClock(time.Now)
		}
	}()
	comment := "https://github.com/acme/api/issues/421#issuecomment-"
	for _, m := range []struct {
		msg   store.SessionMessage
		after time.Duration
		to    string
	}{
		{store.SessionMessage{Surface: "github", Author: store.Actor{ID: "ana", Trusted: true}, Number: 421, URL: comment + "2207",
			Text: "@kojo keep the JSON export working as it is: the billing job still reads it."}, 3 * time.Minute, "subagent:build-feature"},
		{store.SessionMessage{Surface: "dashboard", Author: store.Actor{ID: "bo@acme.test", Name: "Bo", Email: "bo@acme.test", Trusted: true},
			Text: "Name the file users-<date>.csv. Support looks for exports by that name."}, 6 * time.Minute, "orchestrator"},
		{store.SessionMessage{Surface: "github", Author: store.Actor{ID: "ana", Trusted: true}, Number: 421, URL: comment + "2219",
			Text: "@kojo quote every field: some display names contain commas."}, 8*time.Minute + 30*time.Second, ""},
	} {
		at := start.Add(m.after)
		clock(at)
		msg := m.msg
		msg.SessionID = ses.ID
		if err := st.AddSessionMessage(ctx, &msg, 20); err != nil {
			return err
		}
		_ = st.AppendAudit(ctx, store.AuditEntry{Actor: msg.Author.ID, SessionID: ses.ID, Action: "session.message", Target: ses.ID, At: at,
			Detail: raw(map[string]any{"surface": msg.Surface, "seq": msg.Seq, "message": msg.ID})})
		if m.to == "" {
			continue
		}
		read := at.Add(40 * time.Second)
		clock(read)
		if _, err := st.MarkSessionMessages(ctx, ses.ID, []string{msg.ID}, store.MessageDelivered, m.to); err != nil {
			return err
		}
		_ = st.AppendStep(ctx, &store.Step{SessionID: ses.ID, Kind: store.StepMessage, Name: "message from " + msg.Author.ID, Status: "ok",
			Input:  raw(map[string]any{"seq": msg.Seq, "surface": msg.Surface, "author": msg.Author.ID, "text": msg.Text, "url": msg.URL, "sent_at": at}),
			Output: raw(map[string]any{"delivered_to": m.to}), StartedAt: read, EndedAt: read})
	}
	return nil
}
