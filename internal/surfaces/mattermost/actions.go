package mattermost

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// maxActionBody bounds the body of a click. Mattermost sends a few
	// hundred bytes.
	maxActionBody = 64 << 10

	// The keys of a button's context.
	ctxApproval  = "approval"
	ctxValue     = "value"
	ctxThread    = "thread"
	ctxSignature = "signature"

	// signatureVersion is part of what is signed, so that a later scheme
	// cannot be confused with this one.
	signatureVersion = "v1"
)

// actionRequest is what the Mattermost server posts when a user clicks a
// button: who clicked, where, and the context the button was created with.
// Nothing in it is signed by Mattermost; see sign.
type actionRequest struct {
	UserID    string         `json:"user_id"`
	UserName  string         `json:"user_name"`
	ChannelID string         `json:"channel_id"`
	PostID    string         `json:"post_id"`
	Context   map[string]any `json:"context"`
}

// Routes returns the handler to mount on the public server:
// /mattermost/actions, which the Mattermost server calls when a user clicks
// an approval button.
func (a *Adapter) Routes(h chat.Handler) map[string]http.Handler {
	return map[string]http.Handler{
		ActionsPath: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { a.serveAction(w, r, h) }),
	}
}

// sign computes the signature a button carries in its context: the
// HMAC-SHA256, keyed with the action secret, of the channel and thread the
// approval was posted in, the approval's ID and the option's value.
//
// Mattermost keeps a button's context on the server: it is removed from the
// post before a client sees it and sent back only with a click. A request
// with a valid signature therefore comes from the Mattermost server, for a
// button kōjō made, in the channel kōjō put it in. The user ID of the click
// is what the Mattermost server says it is.
func (a *Adapter) sign(channelID, threadID, approvalID, value string) string {
	mac := hmac.New(sha256.New, a.secret)
	for _, field := range []string{signatureVersion, channelID, threadID, approvalID, value} {
		// Length-prefixed, so that no two lists of fields give the same bytes.
		_, _ = fmt.Fprintf(mac, "%d:%s;", len(field), field)
	}
	return hex.EncodeToString(mac.Sum(nil))
}

// verify checks a signature in constant time.
func (a *Adapter) verify(signature, channelID, threadID, approvalID, value string) bool {
	got, err := hex.DecodeString(signature)
	if err != nil || len(got) == 0 {
		return false
	}
	want, _ := hex.DecodeString(a.sign(channelID, threadID, approvalID, value))
	return hmac.Equal(got, want)
}

// serveAction answers a click on a button. A click whose context does not
// carry a valid signature is refused with 401. A valid one is answered with
// 200 once the Handler has it, and when the Handler resolved the approval
// meanwhile, the answer carries the resolved message.
func (a *Adapter) serveAction(w http.ResponseWriter, r *http.Request, h chat.Handler) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxActionBody))
	if err != nil {
		if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "cannot read the request body", http.StatusBadRequest)
		return
	}
	var req actionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		http.Error(w, "the body is not JSON", http.StatusBadRequest)
		return
	}
	approvalID, value := contextString(req.Context, ctxApproval), contextString(req.Context, ctxValue)
	threadID, signature := contextString(req.Context, ctxThread), contextString(req.Context, ctxSignature)
	if !a.verify(signature, req.ChannelID, threadID, approvalID, value) {
		a.log.Warn("mattermost: a click was refused: its context is not signed with the action secret",
			"remote", r.RemoteAddr, "post", req.PostID, "user", req.UserID)
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	if req.UserID == "" || req.PostID == "" || approvalID == "" || value == "" {
		http.Error(w, "the click names no user, post, approval or option", http.StatusBadRequest)
		return
	}
	if threadID == "" {
		// A click on a top-level message starts a thread under it.
		threadID = req.PostID
	}

	// While the click is open, ResolveApproval hands the resolved message
	// to it instead of calling the API.
	open := a.openClick(req.PostID)
	err = a.accept(r.Context(), func(ctx context.Context) error {
		user := a.lookupUser(ctx, req.UserID)
		return h.OnAction(ctx, chat.Action{
			ApprovalID: approvalID,
			Value:      value,
			UserID:     req.UserID,
			UserName:   firstNonEmpty(user.name, req.UserName),
			UserEmail:  user.email,
			Message: chat.MessageRef{
				Thread:    chat.Thread{Surface: Surface, Channel: req.ChannelID, ThreadID: threadID},
				MessageID: req.PostID,
			},
		})
	})
	update := a.closeClick(req.PostID, open)
	if err != nil {
		a.log.Error("mattermost: the handler refused a click", "post", req.PostID, "error", err)
		http.Error(w, "the click could not be accepted", http.StatusInternalServerError)
		return
	}
	// Without an update the answer is an empty object: the message stays.
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(actionResponse{Update: update})
}

// actionResponse is the answer to a click. Update, when set, replaces the
// message the button is on; the server applies it itself, so it works on a
// server that no longer lets the bot edit the post
// (ServiceSettings.PostEditTimeLimit).
type actionResponse struct {
	Update *post `json:"update,omitempty"`
}

// click is a button click whose request is still being answered.
type click struct {
	closed bool  // the answer is on its way: too late for an update
	update *post // what ResolveApproval wants the message to become
}

// openClick registers a click on a post.
func (a *Adapter) openClick(postID string) *click {
	a.clickMu.Lock()
	defer a.clickMu.Unlock()
	c := &click{}
	if a.clicks == nil {
		a.clicks = make(map[string][]*click)
	}
	a.clicks[postID] = append(a.clicks[postID], c)
	return c
}

// closeClick ends a click and returns the update it was given, if any.
// From here on ResolveApproval goes through the API.
func (a *Adapter) closeClick(postID string, c *click) *post {
	a.clickMu.Lock()
	defer a.clickMu.Unlock()
	c.closed = true
	open := a.clicks[postID]
	for i := range open {
		if open[i] == c {
			open = append(open[:i], open[i+1:]...)
			break
		}
	}
	if len(open) == 0 {
		delete(a.clicks, postID)
	} else {
		a.clicks[postID] = open
	}
	return c.update
}

// offerUpdate gives the resolved message to a click on the post that is
// still open. It reports whether there was one.
func (a *Adapter) offerUpdate(postID string, update post) bool {
	a.clickMu.Lock()
	defer a.clickMu.Unlock()
	for _, c := range a.clicks[postID] {
		if !c.closed {
			c.update = &update
			return true
		}
	}
	return false
}

// accept runs work and waits for it up to the ack budget. When work fails
// in that time its error is returned, so that the click is answered with an
// error and the user can click again. When work takes longer, accept
// returns nil and work finishes in the background: it is detached from ctx,
// which ends with the HTTP request.
func (a *Adapter) accept(ctx context.Context, work func(context.Context) error) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), workTimeout)
	done := make(chan error, 1)
	go func() {
		defer cancel()
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("mattermost: the handler panicked: %v", p)
			}
		}()
		done <- work(wctx)
	}()

	timer := time.NewTimer(a.ackBudget)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		go func() {
			if err := <-done; err != nil {
				a.log.Error("mattermost: handling a click failed after it was answered", "error", err)
			}
		}()
		return nil
	}
}

// contextString reads a string out of a button's context.
func contextString(c map[string]any, key string) string {
	s, _ := c[key].(string)
	return s
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
