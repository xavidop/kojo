//go:build integration

package mattermost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// envRealServer turns the test on. It starts a container, so it does
	// not run just because the integration tag is set.
	envRealServer = "KOJO_TEST_MATTERMOST"
	// envImage overrides the image.
	envImage     = "KOJO_TEST_MATTERMOST_IMAGE"
	defaultImage = "mattermost/mattermost-preview:latest"
	// dockerHost is the name a container reaches the host by.
	dockerHost = "host.docker.internal"
)

// realServer is a Mattermost server in a container, and what the test set
// up on it through its API.
type realServer struct {
	t    *testing.T
	base string
}

// do makes an API call with a token and decodes the answer. It returns the
// status and the response headers.
func (m *realServer) do(token, method, path string, in, out any) (int, http.Header) {
	m.t.Helper()
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		require.NoError(m.t, err)
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, m.base+"/api/v4"+path, body)
	require.NoError(m.t, err)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 60 * time.Second}).Do(req)
	require.NoError(m.t, err)
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	require.NoError(m.t, err)
	if out != nil && resp.StatusCode < 300 {
		require.NoError(m.t, json.Unmarshal(raw, out), "%s %s: %s", method, path, raw)
	}
	if resp.StatusCode >= 300 {
		m.t.Logf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, raw)
	}
	return resp.StatusCode, resp.Header
}

// must is do for a call that has to succeed.
func (m *realServer) must(token, method, path string, in, out any) {
	m.t.Helper()
	status, _ := m.do(token, method, path, in, out)
	require.Less(m.t, status, 300, "%s %s", method, path)
}

// signUp creates a user and returns its ID and a session token.
func (m *realServer) signUp(adminToken, username string) (id, token string) {
	m.t.Helper()
	const password = "Kojo-test-pass-1234"
	var u user
	m.must(adminToken, http.MethodPost, "/users", map[string]string{
		"username": username, "email": username + "@example.com", "password": password,
		"first_name": strings.ToUpper(username[:1]) + username[1:], "last_name": "Tester",
	}, &u)
	status, header := m.do("", http.MethodPost, "/users/login", map[string]string{"login_id": username, "password": password}, nil)
	require.Equal(m.t, http.StatusOK, status)
	require.NotEmpty(m.t, header.Get("Token"))
	return u.ID, header.Get("Token")
}

// freePort returns a TCP port nothing listens on.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// startMattermost runs the preview image on a free port and waits until its
// API answers. The container is removed when the test ends.
func startMattermost(t *testing.T) *realServer {
	t.Helper()
	image := os.Getenv(envImage)
	if image == "" {
		image = defaultImage
	}
	port := freePort(t)
	name := fmt.Sprintf("kojo-mattermost-test-%d", os.Getpid())
	base := "http://127.0.0.1:" + strconv.Itoa(port)

	// The preview image is published for amd64 only; on another
	// architecture Docker emulates it.
	out, err := exec.Command("docker", "run", "-d", "--name", name,
		"--platform", "linux/amd64",
		"-p", fmt.Sprintf("127.0.0.1:%d:8065", port),
		"--add-host", dockerHost+":host-gateway",
		"-e", "MM_SERVICESETTINGS_SITEURL="+base,
		"-e", "MM_SERVICESETTINGS_ENABLEBOTACCOUNTCREATION=true",
		// kōjō runs on the host here, which is a private address to the
		// server: it only calls the ones on this list.
		"-e", "MM_SERVICESETTINGS_ALLOWEDUNTRUSTEDINTERNALCONNECTIONS="+dockerHost,
		image).CombinedOutput()
	require.NoError(t, err, "docker run: %s", out)
	t.Cleanup(func() {
		if t.Failed() {
			logs, _ := exec.Command("docker", "logs", "--tail", "40", name).CombinedOutput()
			t.Logf("the last lines of the container's log:\n%s", logs)
		}
		out, err := exec.Command("docker", "rm", "-f", "-v", name).CombinedOutput()
		if err != nil {
			t.Errorf("remove the container %s: %v: %s", name, err, out)
		}
	})

	deadline := time.Now().Add(5 * time.Minute)
	for {
		resp, err := http.Get(base + "/api/v4/system/ping")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		require.True(t, time.Now().Before(deadline), "Mattermost did not come up at %s within 5 minutes", base)
		time.Sleep(2 * time.Second)
	}
	return &realServer{t: t, base: base}
}

// cutter remembers the adapter's network connections, so that the test can
// cut the WebSocket the way a network failure does.
type cutter struct {
	mu    sync.Mutex
	conns []net.Conn
}

func (c *cutter) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err == nil {
		c.mu.Lock()
		c.conns = append(c.conns, conn)
		c.mu.Unlock()
	}
	return conn, err
}

func (c *cutter) cut() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, conn := range c.conns {
		_ = conn.Close()
	}
	c.conns = nil
}

// TestRealServer runs the adapter against a real Mattermost server: a real
// mention and direct message, a threaded reply, and an approval whose
// button is clicked through the server, which then calls the adapter's
// endpoint itself.
func TestRealServer(t *testing.T) {
	if os.Getenv(envRealServer) == "" {
		t.Skipf("%s is not set: the Mattermost adapter was not run against a real server. Set it to 1 to start %s with Docker.", envRealServer, defaultImage)
	}
	if out, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		t.Skipf("Docker is not available, the Mattermost adapter was not run against a real server: %v: %s", err, bytes.TrimSpace(out))
	}

	// kōjō's public server: only the adapter's route. It listens on every
	// interface so that the container can reach it.
	mux := http.NewServeMux()
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	require.NoError(t, err)
	kojo := &httptest.Server{Listener: listener, Config: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}}
	kojo.Start()
	t.Cleanup(kojo.Close)
	kojoPort := listener.Addr().(*net.TCPAddr).Port
	publicURL := fmt.Sprintf("http://%s:%d", dockerHost, kojoPort)
	localURL := fmt.Sprintf("http://127.0.0.1:%d", kojoPort)

	m := startMattermost(t)

	// The first user of a new server is its system admin.
	_, adminToken := m.signUp("", "admin")
	var eng team
	m.must(adminToken, http.MethodPost, "/teams", map[string]string{"name": "eng", "display_name": "Engineering", "type": "O"}, &eng)
	var factory channel
	m.must(adminToken, http.MethodPost, "/channels", map[string]string{"team_id": eng.ID, "name": "factory", "display_name": "Factory", "type": "O"}, &factory)

	// The bot account, its token, and its memberships: what the docs tell
	// an admin to do.
	var bot struct {
		UserID string `json:"user_id"`
	}
	m.must(adminToken, http.MethodPost, "/bots", map[string]string{"username": "kojo", "display_name": "kōjō"}, &bot)
	var botToken struct {
		Token string `json:"token"`
	}
	m.must(adminToken, http.MethodPost, "/users/"+bot.UserID+"/tokens", map[string]string{"description": "kojo"}, &botToken)
	require.NotEmpty(t, botToken.Token)

	join := func(userID string) {
		m.must(adminToken, http.MethodPost, "/teams/"+eng.ID+"/members", map[string]string{"team_id": eng.ID, "user_id": userID}, nil)
		m.must(adminToken, http.MethodPost, "/channels/"+factory.ID+"/members", map[string]string{"user_id": userID}, nil)
	}
	join(bot.UserID)
	anaID, anaToken := m.signUp(adminToken, "ana")
	join(anaID)

	say := func(token, channelID, text, rootID string) post {
		var p post
		m.must(token, http.MethodPost, "/posts", post{ChannelID: channelID, Message: text, RootID: rootID}, &p)
		return p
	}
	fetch := func(postID string) post {
		var p post
		m.must(anaToken, http.MethodGet, "/posts/"+postID, nil, &p)
		return p
	}

	logs := &syncBuffer{}
	adapter, err := New(
		config.Mattermost{URL: m.base, Token: botToken.Token, ActionSecret: "integration-action-secret"},
		publicURL,
		WithLogger(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("the adapter's log:\n%s", logs.String())
		}
	})
	wire := &cutter{}
	adapter.dialer.NetDialContext = wire.dial
	adapter.backoffMin, adapter.backoffMax = 2*time.Second, 4*time.Second

	handler := &recorder{}
	for path, h := range adapter.Routes(handler) {
		mux.Handle(path, h)
	}
	s := &stack{adapter: adapter, handler: handler, logs: logs}

	t.Run("check", func(t *testing.T) {
		require.NoError(t, adapter.Check(ctxT(t)))
		id, known := adapter.identity()
		require.True(t, known)
		assert.Equal(t, identity{userID: bot.UserID, username: "kojo", isBot: true}, id)

		wrong, err := New(config.Mattermost{URL: m.base, Token: "not-a-token"}, publicURL, quiet())
		require.NoError(t, err)
		assert.ErrorContains(t, wrong.Check(ctxT(t)), "does not accept the token")
		assert.ErrorIs(t, wrong.Run(ctxT(t), handler), errRefused, "Run gives up on a refused token")
	})

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan error, 1)
	go func() { runDone <- adapter.Run(ctx, handler) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-runDone:
			assert.NoError(t, err)
		case <-time.After(10 * time.Second):
			t.Error("Run did not return")
		}
	})
	require.Eventually(t, func() bool { return strings.Contains(logs.String(), "mattermost: connected") },
		30*time.Second, 50*time.Millisecond, "the WebSocket should connect")

	var root post
	t.Run("a mention becomes a message", func(t *testing.T) {
		say(anaToken, factory.ID, "nobody is addressed here", "")
		say(anaToken, factory.ID, "@channel this is not for the bot either", "")
		root = say(anaToken, factory.ID, "@kojo fix the login bug", "")

		got := s.waitMessages(t, 1)
		assert.Equal(t, chat.Incoming{
			Thread:    chat.Thread{Surface: Surface, Channel: factory.ID, ThreadID: root.ID},
			MessageID: root.ID,
			UserID:    anaID,
			UserName:  "Ana Tester",
			UserEmail: "ana@example.com",
			Text:      "fix the login bug",
		}, got[0])
		assert.Len(t, handler.Messages(), 1, "the posts before it were not for the bot")
	})

	t.Run("the reply goes into the thread", func(t *testing.T) {
		ref, err := adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID, ThreadID: root.ID},
			chat.Outgoing{Text: "On it, @ana.\n\n```go\nfmt.Println(\"hi\")\n```"})
		require.NoError(t, err)
		p := fetch(ref.MessageID)
		assert.Equal(t, root.ID, p.RootID)
		assert.Equal(t, bot.UserID, p.UserID)
		assert.Equal(t, "On it, @\u200bana.\n\n```go\nfmt.Println(\"hi\")\n```", p.Message)

		require.NoError(t, adapter.Update(ctxT(t), ref, chat.Outgoing{Text: "Done."}))
		assert.Equal(t, "Done.", fetch(ref.MessageID).Message)

		// The bot's own posts came back over the WebSocket and were ignored.
		time.Sleep(500 * time.Millisecond)
		assert.Len(t, handler.Messages(), 1)
	})

	t.Run("a mention in what kōjō posts notifies nobody", func(t *testing.T) {
		mentions := func() int {
			var unread struct {
				MentionCount int `json:"mention_count"`
			}
			m.must(anaToken, http.MethodGet, "/users/"+anaID+"/channels/"+factory.ID+"/unread", nil, &unread)
			return unread.MentionCount
		}
		before := mentions()
		_, err := adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID}, chat.Outgoing{Text: "The fix by @ana is in, @channel and @all."})
		require.NoError(t, err)
		_, err = adapter.AskApproval(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID},
			chat.Approval{ID: "ap_real_0", Title: "Merge the fix by @ana?", Text: "cc @ana @channel"})
		require.NoError(t, err)
		assert.Equal(t, before, mentions(), "the server counts no mention of ana")

		// The same text posted as it is does mention her: the count works.
		say(botToken.Token, factory.ID, "The fix by @ana is in.", "")
		assert.Equal(t, before+1, mentions())
	})

	t.Run("a long reply is split", func(t *testing.T) {
		text := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 1000)+"\n\n", 7))
		ref, err := adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID, ThreadID: root.ID}, chat.Outgoing{Text: text})
		require.NoError(t, err)
		var thread struct {
			Posts map[string]post `json:"posts"`
		}
		m.must(anaToken, http.MethodGet, "/posts/"+root.ID+"/thread", nil, &thread)
		parts := 0
		for _, p := range thread.Posts {
			if strings.HasPrefix(p.Message, "word ") {
				parts++
				assert.LessOrEqual(t, utf8.RuneCountInString(p.Message), maxPostRunes)
			}
		}
		assert.Equal(t, 3, parts)
		assert.True(t, strings.HasPrefix(fetch(ref.MessageID).Message, "word "))
	})

	t.Run("a direct message becomes a message", func(t *testing.T) {
		var dm channel
		m.must(anaToken, http.MethodPost, "/channels/direct", []string{anaID, bot.UserID}, &dm)
		p := say(anaToken, dm.ID, "what is running?", "")

		got := s.waitMessages(t, 2)
		assert.Equal(t, chat.Incoming{
			Thread:    chat.Thread{Surface: Surface, Channel: dm.ID, ThreadID: p.ID},
			MessageID: p.ID,
			UserID:    anaID,
			UserName:  "Ana Tester",
			UserEmail: "ana@example.com",
			Text:      "what is running?",
			Direct:    true,
		}, got[1])

		// A message nobody asked for, addressed by name.
		ref, err := adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: "@ana"}, chat.Outgoing{Text: "Your audit is done."})
		require.NoError(t, err)
		assert.Equal(t, dm.ID, ref.Thread.Channel)
		ref, err = adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: "eng/factory"}, chat.Outgoing{Text: "Nightly run: nothing to report."})
		require.NoError(t, err)
		assert.Equal(t, factory.ID, ref.Thread.Channel)
		ref, err = adapter.Post(ctxT(t), chat.Thread{Surface: Surface, Channel: "factory"}, chat.Outgoing{Text: "Same, by channel name alone."})
		require.NoError(t, err)
		assert.Equal(t, factory.ID, ref.Thread.Channel)
	})

	approval := chat.Approval{ID: "ap_real_1", Title: "Open the pull request?", Text: "Branch `kojo/fix-login` is ready: **3** files changed."}
	// Like the engine, resolve the approval while the click is handled.
	handler.mu.Lock()
	handler.onAction = func(a chat.Action) {
		ap := approval
		ap.ID = a.ApprovalID
		assert.NoError(t, adapter.ResolveApproval(context.Background(), a.Message, ap, "Approved by "+a.UserName))
	}
	handler.mu.Unlock()

	// actionIDs reads the buttons of a post the way a client sees them.
	actionIDs := func(postID string) []string {
		raw, err := json.Marshal(fetch(postID).Props["attachments"])
		require.NoError(t, err)
		assert.NotContains(t, string(raw), "integration", "the server shows no client where a button leads")
		assert.NotContains(t, string(raw), "signature", "nor the signed context")
		var atts []struct {
			Text    string `json:"text"`
			Actions []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"actions"`
		}
		require.NoError(t, json.Unmarshal(raw, &atts))
		require.Len(t, atts, 1)
		var ids []string
		for _, a := range atts[0].Actions {
			ids = append(ids, a.ID)
		}
		return ids
	}
	attachmentText := func(postID string) string {
		raw, err := json.Marshal(fetch(postID).Props["attachments"])
		require.NoError(t, err)
		var atts []attachment
		require.NoError(t, json.Unmarshal(raw, &atts))
		require.Len(t, atts, 1)
		return atts[0].Text
	}

	t.Run("an approval is asked, clicked and resolved", func(t *testing.T) {
		ref, err := adapter.AskApproval(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID, ThreadID: root.ID}, approval)
		require.NoError(t, err)
		ids := actionIDs(ref.MessageID)
		require.Len(t, ids, 2, "Approve and Deny")

		// A request that does not come from the server, with a context
		// somebody made up.
		status, _ := postJSON(t, localURL+ActionsPath, map[string]any{
			"user_id": anaID, "post_id": ref.MessageID, "channel_id": factory.ID,
			"context": map[string]string{"approval": approval.ID, "value": "approve", "thread": root.ID, "signature": strings.Repeat("0", 64)},
		})
		assert.Equal(t, http.StatusUnauthorized, status)
		assert.Empty(t, handler.Actions(), "a forged click does not reach the handler")

		// The real click: the client asks the server, the server calls kōjō.
		var clicked struct {
			Status string `json:"status"`
		}
		m.must(anaToken, http.MethodPost, "/posts/"+ref.MessageID+"/actions/"+ids[0], map[string]string{}, &clicked)
		assert.Equal(t, "OK", clicked.Status)

		actions := handler.Actions()
		require.Len(t, actions, 1)
		assert.Equal(t, chat.Action{
			ApprovalID: approval.ID,
			Value:      "approve",
			UserID:     anaID,
			UserName:   "Ana Tester",
			UserEmail:  "ana@example.com",
			Message:    chat.MessageRef{Thread: chat.Thread{Surface: Surface, Channel: factory.ID, ThreadID: root.ID}, MessageID: ref.MessageID},
		}, actions[0])

		assert.Empty(t, actionIDs(ref.MessageID), "the buttons are gone")
		assert.Equal(t, "Branch `kojo/fix-login` is ready: **3** files changed.\n\nApproved by Ana Tester", attachmentText(ref.MessageID))
		assert.Equal(t, root.ID, fetch(ref.MessageID).RootID)
	})

	t.Run("an approval is resolved on a server that limits edits", func(t *testing.T) {
		ap := approval
		ap.ID = "ap_real_2"
		ref, err := adapter.AskApproval(ctxT(t), chat.Thread{Surface: Surface, Channel: factory.ID}, ap)
		require.NoError(t, err)
		ids := actionIDs(ref.MessageID)
		require.Len(t, ids, 2)

		m.must(adminToken, http.MethodPut, "/config/patch", map[string]any{"ServiceSettings": map[string]any{"PostEditTimeLimit": 1}}, nil)
		defer m.must(adminToken, http.MethodPut, "/config/patch", map[string]any{"ServiceSettings": map[string]any{"PostEditTimeLimit": -1}}, nil)
		time.Sleep(2500 * time.Millisecond)

		// Past the limit the API refuses the edit…
		assert.ErrorContains(t, adapter.ResolveApproval(ctxT(t), ref, ap, "too late"), "HTTP 400")
		assert.Len(t, actionIDs(ref.MessageID), 2)

		// …and a click still resolves the approval, because its answer
		// carries the resolved message.
		m.must(anaToken, http.MethodPost, "/posts/"+ref.MessageID+"/actions/"+ids[1], map[string]string{}, nil)
		actions := handler.Actions()
		require.Len(t, actions, 2)
		assert.Equal(t, "deny", actions[1].Value)
		assert.Equal(t, ref.MessageID, actions[1].Message.Thread.ThreadID, "a click on a top-level approval starts a thread under it")
		assert.Empty(t, actionIDs(ref.MessageID))
		assert.True(t, strings.HasSuffix(attachmentText(ref.MessageID), "\n\nApproved by Ana Tester"), "the handler of this test writes that for any click")
	})

	t.Run("the stream resumes after the connection is cut", func(t *testing.T) {
		before := len(handler.Messages())
		wire.cut()
		// The adapter waits two seconds before it reconnects.
		missed := say(anaToken, factory.ID, "@kojo did you get this?", "")

		got := s.waitMessages(t, before+1)
		assert.Equal(t, missed.ID, got[before].MessageID, "the server replays the message sent during the gap")
		assert.Contains(t, logs.String(), "connection resumed")
		assert.NotContains(t, logs.String(), "could not resume")

		after := say(anaToken, factory.ID, "@kojo and this?", "")
		got = s.waitMessages(t, before+2)
		assert.Equal(t, after.ID, got[before+1].MessageID)
		time.Sleep(500 * time.Millisecond)
		assert.Len(t, handler.Messages(), before+2, "nothing is delivered twice")
	})

	t.Run("a message arrives without an email when the server hides it", func(t *testing.T) {
		m.must(adminToken, http.MethodPut, "/config/patch", map[string]any{"PrivacySettings": map[string]any{"ShowEmailAddress": false}}, nil)
		defer m.must(adminToken, http.MethodPut, "/config/patch", map[string]any{"PrivacySettings": map[string]any{"ShowEmailAddress": true}}, nil)
		// A user the adapter has not looked up before.
		bobID, bobToken := m.signUp(adminToken, "bob")
		join(bobID)
		before := len(handler.Messages())
		p := say(bobToken, factory.ID, "@kojo who am I to you?", "")

		got := s.waitMessages(t, before+1)
		assert.Equal(t, p.ID, got[before].MessageID)
		assert.Equal(t, bobID, got[before].UserID)
		assert.Equal(t, "Bob Tester", got[before].UserName)
		assert.Empty(t, got[before].UserEmail, "the bot may not read emails: the request runs untrusted")
	})

	assert.NotContains(t, logs.String(), botToken.Token, "the token is never logged")
	assert.NotContains(t, logs.String(), "integration-action-secret")
}
