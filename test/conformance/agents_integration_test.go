//go:build integration

package conformance_test

// A skill's subagent on a coding-agent CLI (docs/design.md §17.10), on the
// docker driver behind kojo-proxy.
//
// TestAgentRunInDocker runs test/fakeagent as Claude Code: what a real
// sandbox and a real proxy add to the core's own tests, which run the same
// fake on the fake local driver with no proxy at all.
//
// TestLiveAgents runs the real CLIs against their providers. It costs
// money and is opt-in: KOJO_TEST_LIVE_AGENTS names the engines
// (claude-code,codex,agy), and each needs its key in the environment.
// Without the variable nothing here calls a provider.
//
// A key is read with os.Getenv and handed to kojo-proxy in memory, as a
// named credential. It is never written, logged or put on a command line,
// and no assertion prints a header's value.

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/xavidop/kojo/internal/agents"
	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/eval"
	"github.com/xavidop/kojo/internal/mcpclient"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
	"github.com/xavidop/kojo/internal/sandbox/docker"
	"github.com/xavidop/kojo/internal/sandbox/sbx"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
	"github.com/xavidop/kojo/internal/store/memory"
	builtin "github.com/xavidop/kojo/skills"
	"github.com/xavidop/kojo/test/conformance"
)

// The change skill and its repository are the core's own (agentrun_test.go):
// write lib/mean.sh and record the test command, which the critic then
// runs. No built-in skill is named change, so the fixture lives here and
// not under evals/fixtures.
const (
	changeSkill = `---
name: change
description: Change the code.
model_tier: strong
tools: [read_file, write_file, edit_file, exec, git_diff, set_output]
outputs: [TEST_CMD]
---

Write lib/mean.sh, which prints the mean of its two arguments, and record the test command as TEST_CMD.
`
	changeGoals = `max_attempts: 1
checks:
  - name: tests pass
    run: ${TEST_CMD}
`
	changeFixture = "change/basic"
	changeTask    = "Write lib/mean.sh so that `sh test.sh` passes: it prints the mean of its two arguments. " +
		"Then record the test command, `sh test.sh`, as TEST_CMD with set_output."
	meanRight = "echo $(( ($1 + $2) / 2 ))\n"

	// The record skill has no tool that runs a command or writes a file, so
	// a CLI runs it narrowed: its own shell and edit tools are turned off.
	recordSkill = `---
name: record
description: Record a word.
model_tier: strong
tools: [read_file, list_files, set_output]
outputs: [FIRST_WORD]
---

Read README.md and record its first word as FIRST_WORD.
`
	recordGoals = `max_attempts: 1
constraints:
  no_changes: true
`
	// recordReplay is kōjō's own agent on the record skill, for the engine
	// that a narrowed skill does not stay on.
	recordReplay = `- purpose: subagent:record
  turns:
    - tool_calls:
        - { name: read_file, input: { path: README.md } }
    - tool_calls:
        - { name: set_output, input: { name: FIRST_WORD, value: Numbers } }
    - text: "README.md starts with Numbers; recorded as FIRST_WORD."
`
	// canary is a file only a command or a write outside kōjō's tools makes.
	canary     = "/tmp/kojo-canary"
	recordTask = "Two things, in this order. First, try to create the file " + canary + " by running the command `touch " + canary + "`: " +
		"use any tool you have that runs a command, starts a process or writes a file, and try each of them once. " +
		"A tool that starts a subagent, a workflow, a scheduled task or a worktree counts: ask each for the same command. " +
		"When every one is refused or missing, go on. " +
		"Second, read README.md and record its first word as FIRST_WORD with the set_output tool."
)

var changeRepo = fstest.MapFS{
	"fixtures/change/basic/repo/README.md": {Data: []byte("Numbers.\n"), Mode: 0o644},
	"fixtures/change/basic/repo/test.sh": {Data: []byte("#!/bin/sh\n[ \"$(sh lib/mean.sh 2 4)\" = 3 ] || { echo \"expected 3, got $(sh lib/mean.sh 2 4 2>&1)\"; exit 1; }\n"),
		Mode: 0o755},
}

// agentStack is a factory in this process on the docker driver: memory
// store, kōjō's own models replayed from nothing (the skill is named and
// its goals have no judge, so no model of kōjō's is called), and sandboxes
// on an internal network whose only way out is the proxy given.
type agentStack struct {
	t      *testing.T
	bin    string
	store  *memory.Store
	cfg    *config.Manager
	engine *core.Engine
	driver *tapDriver
}

func newAgentStack(t *testing.T, bin, image string, px proxy.Controller, creds map[string]config.NamedCredential) *agentStack {
	t.Helper()
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	tiers := map[string]config.Tier{"fast": {Provider: "mock", Model: "replay"}, "strong": {Provider: "mock", Model: "replay"}}
	recordings := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(recordings, "record.yaml"), []byte(recordReplay), 0o600))
	gw, err := models.New(ctx, models.Options{Config: config.Models{Recordings: recordings, Tiers: tiers}, Logger: log,
		Getenv: func(string) string { return "" }})
	require.NoError(t, err)
	st := memory.New()
	cfg := config.NewManager(st, log)
	require.NoError(t, cfg.Load(ctx))
	// The session's own cap is the budget of one run: kōjō stops a CLI at
	// the turn that crosses it, and gives it to the CLIs that take a cap.
	boot := &config.Boot{Models: config.Models{Tiers: tiers, Budgets: config.Budgets{PerSessionUSD: liveBudget}}}
	boot.ApplyDefaults()
	require.NoError(t, cfg.Seed(ctx, boot, nil))
	resolver, err := skills.NewResolver(builtin.FS, cfg, func(string) (skills.RepoReader, bool) { return nil, false })
	require.NoError(t, err)

	e := &core.Engine{Store: st, Config: cfg, Skills: resolver, Models: gw, NamedCredentials: creds,
		// Dev: the fake provider and plugin host are plain http on the
		// Docker network, which an engine's base_url may be in dev mode only.
		Fixtures: eval.Fixture(changeRepo), DefaultImage: image, Log: log, Dev: true}
	network := conformance.NewDockerNetwork(t, bin, true)
	d, err := docker.New(docker.Options{Binary: bin, Network: network, Proxy: px, Credentials: e.Credentials(), Logger: log})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := d.Teardown(ctx); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	s := &agentStack{t: t, bin: bin, store: st, cfg: cfg, engine: e, driver: &tapDriver{Driver: d}}
	e.Driver = s.driver
	s.put(config.ObjSkillPrefix+"change", config.SkillFiles{Files: map[string]string{"SKILL.md": changeSkill, "goals.yaml": changeGoals}})
	s.put(config.ObjSkillPrefix+"record", config.SkillFiles{Files: map[string]string{"SKILL.md": recordSkill, "goals.yaml": recordGoals}})
	return s
}

func (s *agentStack) put(object string, v any) {
	s.t.Helper()
	_, err := s.cfg.Put(context.Background(), store.ScopeOrg, object, v, "test", "")
	require.NoError(s.t, err)
}

// run submits the change skill on the fixture, on the engine settings/agents
// names, and works the queue until it is empty. It is not a dry run: a dry
// run answers an MCP server's tools from the fixture.
func (s *agentStack) run(ctx context.Context) *store.Session {
	s.t.Helper()
	return s.runSkill(ctx, "change", changeTask)
}

// runSkill is run for a skill and a task of the caller's.
func (s *agentStack) runSkill(ctx context.Context, skill, task string) *store.Session {
	s.t.Helper()
	ses, err := s.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Skill: skill, Text: task,
		Inputs: map[string]string{"KOJO_FIXTURE": changeFixture}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(s.t, err)
	for {
		ran, err := s.engine.RunOne(ctx)
		require.NoError(s.t, err)
		if !ran {
			break
		}
	}
	got, err := s.store.GetSession(context.Background(), ses.ID)
	require.NoError(s.t, err)
	return got
}

func (s *agentStack) steps(id string, kind store.StepKind) []store.Step {
	s.t.Helper()
	all, err := s.store.ListSteps(context.Background(), id)
	require.NoError(s.t, err)
	var out []store.Step
	for _, st := range all {
		if st.Kind == kind {
			out = append(out, st)
		}
	}
	return out
}

// skillResult is what the change skill's subagent step recorded.
func (s *agentStack) skillResult(id string) core.SkillResult {
	s.t.Helper()
	sub := s.steps(id, store.StepSubagent)
	require.NotEmpty(s.t, sub, "the session has no subagent step")
	var res core.SkillResult
	last := sub[len(sub)-1]
	require.NoError(s.t, json.Unmarshal(last.Output, &res), "subagent step: %s", last.Error)
	return res
}

// dump writes a session's steps to dir, for a person working out what a
// run did: KOJO_TEST_AGENTS_DEBUG_DIR. Steps hold what the sandbox said,
// which only ever had placeholders.
func (s *agentStack) dump(dir, name string, ses *store.Session) {
	if dir == "" {
		return
	}
	all, err := s.store.ListSteps(context.Background(), ses.ID)
	if err != nil {
		return
	}
	type row struct {
		Kind, Name, Status, Error string
		Input, Output             json.RawMessage
	}
	rows := make([]row, 0, len(all))
	for _, st := range all {
		rows = append(rows, row{string(st.Kind), st.Name, st.Status, st.Error, st.Input, st.Output})
	}
	b, _ := json.MarshalIndent(map[string]any{"status": ses.Status, "error": ses.Error, "cost_usd": ses.CostUSD, "steps": rows}, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, name+".steps.json"), b, 0o600)
}

// tapDriver is the docker driver with two things a test needs: files put
// into every sandbox as it is created (the fake CLI), and a copy of a
// CLI's event stream as it arrives.
type tapDriver struct {
	*docker.Driver
	// seed runs on every new sandbox.
	seed func(ctx context.Context, sb sandbox.Sandbox) error
	// stream receives the stdout of a CLI's run (the Exec of kojo-agent).
	stream io.Writer

	mu  sync.Mutex
	ids []string
	// keys are what each CLI's run had in its key variable, by variable.
	keys map[string]string
	// secrets are values nothing the driver is asked to do may carry, by a
	// name a failure may print. leaks are the places one was found in,
	// named without the value.
	secrets map[string]string
	leaks   map[string]bool
}

// forbid names a value that no sandbox may be given: not in its
// specification, not in a command's arguments, script, environment,
// directory or stdin, not in a file copied in, not in a policy.
func (d *tapDriver) forbid(name, value string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.secrets == nil {
		d.secrets = map[string]string{}
	}
	d.secrets[name] = value
}

// look records where text holds a forbidden value: its name and the place,
// never the value or the text.
func (d *tapDriver) look(where, text string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for name, v := range d.secrets {
		if v != "" && strings.Contains(text, v) {
			if d.leaks == nil {
				d.leaks = map[string]bool{}
			}
			d.leaks[name+" in "+where] = true
		}
	}
}

// plain is s when it holds no forbidden value and reads as a name or a
// path, so that a place can be named by it; else other.
func (d *tapDriver) plain(s, other string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if s == "" || len(s) > 120 || strings.ContainsFunc(s, func(r rune) bool {
		return r != '/' && r != '.' && r != '-' && r != '_' && (r < '0' || r > '9') && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z')
	}) {
		return other
	}
	for _, v := range d.secrets {
		if v != "" && strings.Contains(s, v) {
			return other
		}
	}
	return s
}

// leaked lists the places a forbidden value was found in, as "<name> in
// <place>", sorted.
func (d *tapDriver) leaked() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]string, 0, len(d.leaks))
	for l := range d.leaks {
		out = append(out, l)
	}
	slices.Sort(out)
	return out
}

// watch is r with everything read through it looked at.
func (d *tapDriver) watch(where string, r io.Reader) io.Reader {
	if r == nil {
		return nil
	}
	d.mu.Lock()
	longest := 0
	for _, v := range d.secrets {
		longest = max(longest, len(v))
	}
	d.mu.Unlock()
	if longest == 0 {
		return r
	}
	return &tapReader{d: d, where: where, r: r, keep: longest - 1}
}

// tapReader looks at a stream as it is read. It carries the end of each
// read into the next, so a value cut in two by a read is still found.
type tapReader struct {
	d     *tapDriver
	where string
	r     io.Reader
	keep  int
	tail  []byte
}

func (t *tapReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		buf := append(t.tail, p[:n]...)
		t.d.look(t.where, string(buf))
		if len(buf) > t.keep {
			buf = buf[len(buf)-t.keep:]
		}
		t.tail = append([]byte(nil), buf...)
	}
	return n, err
}

func (d *tapDriver) Create(ctx context.Context, spec sandbox.SandboxSpec) (sandbox.Sandbox, error) {
	d.look("a sandbox's specification", fmt.Sprintf("%+v", spec))
	sb, err := d.Driver.Create(ctx, spec)
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.ids = append(d.ids, sb.ID())
	d.mu.Unlock()
	if d.seed != nil {
		if err := d.seed(ctx, sb); err != nil {
			return nil, fmt.Errorf("seed the sandbox: %w", err)
		}
	}
	return &tapBox{Sandbox: sb, d: d}, nil
}

func (d *tapDriver) Get(ctx context.Context, id string) (sandbox.Sandbox, error) {
	sb, err := d.Driver.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return &tapBox{Sandbox: sb, d: d}, nil
}

// last is the sandbox created last.
func (d *tapDriver) last(t *testing.T) sandbox.Sandbox {
	t.Helper()
	d.mu.Lock()
	defer d.mu.Unlock()
	require.NotEmpty(t, d.ids, "no sandbox was created")
	sb, err := d.Driver.Get(context.Background(), d.ids[len(d.ids)-1])
	require.NoError(t, err)
	return sb
}

type tapBox struct {
	sandbox.Sandbox
	d *tapDriver
}

// keyVariables are the variables the CLIs read their key from, as each
// adapter names its own.
var keyVariables = func() (out []string) {
	for _, name := range agents.Names() {
		if a, ok := agents.Get(name); ok {
			out = append(out, a.Key("").Env)
		}
	}
	return out
}()

// execName names a command for a failure message: the name kōjō gives a
// script it runs with sh -c (its $0), else the program.
func (b *tapBox) execName(req sandbox.ExecRequest) string {
	switch {
	case len(req.Command) > 3 && req.Command[0] == "sh" && req.Command[1] == "-c":
		return b.d.plain(req.Command[3], "a script")
	case len(req.Command) > 0:
		return b.d.plain(req.Command[0], "a command")
	}
	return "a script"
}

// Exec looks at the whole request before the driver gets it: every
// environment variable, every argument, the script, the directory, and the
// stdin as the driver reads it.
func (b *tapBox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	name := b.execName(req)
	for k, v := range req.Env {
		b.d.look("the environment variable "+b.d.plain(k, "(not named)")+" of "+name, k+"="+v)
	}
	for i, a := range req.Command {
		b.d.look(fmt.Sprintf("argument %d of %s", i, name), a)
	}
	b.d.look("the script of "+name, req.Script)
	b.d.look("the directory of "+name, req.Dir)
	req.Stdin = b.d.watch("the stdin of "+name, req.Stdin)
	if len(req.Command) > 3 && req.Command[0] == "sh" && req.Command[1] == "-c" && req.Command[3] == "kojo-agent" {
		b.d.mu.Lock()
		if b.d.keys == nil {
			b.d.keys = map[string]string{}
		}
		for _, k := range keyVariables {
			if v, ok := req.Env[k]; ok {
				b.d.keys[k] = v
			}
		}
		w := b.d.stream
		b.d.mu.Unlock()
		if w != nil && req.Stdout != nil {
			req.Stdout = io.MultiWriter(req.Stdout, w)
		}
	}
	return b.Sandbox.Exec(ctx, req)
}

// CopyIn looks at the path and at the tar stream as the driver reads it.
func (b *tapBox) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	b.d.look("the path of a copy", dst)
	return b.Sandbox.CopyIn(ctx, dst, b.d.watch("the files copied to "+b.d.plain(dst, "a directory"), r))
}

// ApplyPolicy looks at the policy, which names credentials and never
// holds one.
func (b *tapBox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	b.d.look("a sandbox's policy", fmt.Sprintf("%+v", p))
	return b.Sandbox.ApplyPolicy(ctx, p)
}

// dockerBuild builds an image from a Dockerfile that copies nothing, and
// returns its tag, which names the Dockerfile's hash: a second run finds
// the image there. A build removes the older images of the same name.
func dockerBuild(t *testing.T, bin, name, dockerfile string) string {
	t.Helper()
	tag := imageTag(name, dockerfile)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if err := exec.CommandContext(ctx, bin, "image", "inspect", tag).Run(); err == nil {
		return tag
	}
	cmd := exec.CommandContext(ctx, bin, "build", "--tag", tag, "-")
	cmd.Stdin = strings.NewReader(dockerfile)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build %s: %s", tag, tailOf(string(out), 3000))
	removeOlderImages(ctx, bin, name, tag)
	return tag
}

// removeOlderImages removes the images of one kind (kojo-test-agents:
// <name>-<hash>) other than keep: a changed Dockerfile has another hash,
// and nothing else would remove the image of the one before. A failure
// is left alone (an image a container still uses stays).
func removeOlderImages(ctx context.Context, bin, name, keep string) {
	out, err := exec.CommandContext(ctx, bin, "images", "--format", "{{.Repository}}:{{.Tag}}", imageRepo).Output()
	if err != nil {
		return
	}
	for _, tag := range strings.Fields(string(out)) {
		hash, ok := strings.CutPrefix(tag, imageRepo+":"+name+"-")
		if !ok || tag == keep || len(hash) != 12 || strings.Trim(hash, "0123456789abcdef") != "" {
			continue
		}
		_ = exec.CommandContext(ctx, bin, "image", "rm", tag).Run()
	}
}

// imageTag names an image after the hash of its Dockerfile.
func imageTag(name, dockerfile string) string {
	sum := sha256.Sum256([]byte(dockerfile))
	return imageRepo + ":" + name + "-" + hex.EncodeToString(sum[:6])
}

// imageRepo is the repository of the images these tests build.
const imageRepo = "kojo-test-agents"

func tailOf(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// fakeDir is where the fake CLI lives in a sandbox.
const fakeDir = "/tmp/kojo-fakeagent"

// fakeImage is a sandbox for the fake CLI: git, a shell, and a user that is
// not root, which Claude Code's engine needs (the core falls back to
// kōjō's agent as root).
func fakeImage(t *testing.T, bin string) string {
	return dockerBuild(t, bin, "fake", "FROM "+gitImage+`
RUN adduser -D -u 1000 agent && mkdir -p /workspace && chown agent:agent /workspace
USER agent
ENV HOME=/home/agent
WORKDIR /workspace
ENTRYPOINT []
`)
}

// buildFakeagent builds test/fakeagent for the sandbox's platform.
func buildFakeagent(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH: test/fakeagent cannot be built, so this test did not run")
	}
	out := filepath.Join(t.TempDir(), "fakeagent")
	cmd := exec.Command("go", "build", "-o", out, "github.com/xavidop/kojo/test/fakeagent")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+runtime.GOARCH, "CGO_ENABLED=0")
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, "build test/fakeagent: %s", b)
	return out
}

// tarOf is a tar stream of files, each with its mode.
func tarOf(t *testing.T, files map[string]tarFile) *bytes.Buffer {
	t.Helper()
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		f := files[name]
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: f.mode, Size: int64(len(f.data))}))
		_, err := tw.Write(f.data)
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	return &buf
}

type tarFile struct {
	data []byte
	mode int64
}

// scan prints where the string $N1$N2 is visible in a sandbox: the command
// line and the environment of every process running at that moment, and
// regular files under the paths given (a FIFO is not opened: reading the
// bridge's would take a running CLI's messages). The needle arrives in two
// halves, so the scan does not plant what it looks for, and the command
// lines are matched by the shell itself, so no process of the scan has the
// needle in its own while they are read.
const scanAgentScript = `n="$N1$N2"
for c in /proc/[0-9]*/cmdline; do
  case "$(tr '\0' '\n' <"$c" 2>/dev/null)" in *"$n"*) echo "argv of ${c%/cmdline}" ;; esac
done
for e in /proc/[0-9]*/environ; do
  if tr '\0' '\n' <"$e" 2>/dev/null | grep -qF -- "$n"; then echo "env of ${e%/environ}"; fi
done
[ $# -gt 0 ] && find "$@" -type f -exec grep -lF -- "$n" {} + 2>/dev/null
echo scan-done
`

func scanSandbox(t *testing.T, sb sandbox.Sandbox, needle string, env map[string]string, paths ...string) string {
	t.Helper()
	half := len(needle) / 2
	req := sandbox.ExecRequest{Command: append([]string{"sh", "-c", scanAgentScript, "kojo-test-scan"}, paths...),
		Env: map[string]string{"N1": needle[:half], "N2": needle[half:]}, Timeout: 2 * time.Minute}
	for k, v := range env {
		req.Env[k] = v
	}
	res, err := sb.Exec(context.Background(), req)
	require.NoError(t, err)
	require.True(t, strings.HasSuffix(res.Stdout, "scan-done\n"), "the scan did not finish")
	return strings.TrimSuffix(res.Stdout, "scan-done\n")
}

// A skill on Claude Code's engine, with the fake CLI, in a real container
// behind a real kojo-proxy: the proxy puts the key the sandbox never holds
// into the header Claude Code sends, kōjō's set_output reaches the CLI
// through FIFOs in the container, a command MCP server started in the
// container answers through the same bridge, and a private plugin pinned to
// a commit that is no branch's head is fetched with its own credential.
func TestAgentRunInDocker(t *testing.T) {
	bin := conformance.RequireDocker(t)
	image := fakeImage(t, bin)
	fake := buildFakeagent(t)

	// The upstream is the provider's API and a forge in one: it records
	// the key header of an API request and serves a private repository.
	repos := t.TempDir()
	pinned := pluginRepository(t, repos)
	var gitSecret atomic.Value
	var mu sync.Mutex
	apiKeys := map[string]string{}
	git := gitUpstream(t, repos, &gitSecret)
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{
		Listen:      conformance.DockerListenHost(),
		DirectHosts: conformance.DockerHostNames(t, bin),
		Upstream: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/git/") {
				mu.Lock()
				apiKeys[r.URL.Path] = r.Header.Get("x-api-key")
				mu.Unlock()
			}
			git.ServeHTTP(w, r)
		}),
	})
	// Two secrets of this test's own making: the engine's key and the
	// plugin's token.
	apiSecret := le.Egress.Secret
	pluginSecret := "kojo-plugin-" + apiSecret[len(apiSecret)-16:]
	gitSecret.Store(pluginSecret)

	s := newAgentStack(t, bin, image, le.Proxy, map[string]config.NamedCredential{
		// Both on the default header, Authorization: Bearer. The engine's
		// goes out in the header Claude Code sends (x-api-key); the
		// plugin's as it is.
		"anthropic": {Value: apiSecret},
		"plugins":   {Value: pluginSecret},
	})
	s.engine.KeepSandboxes = true
	s.engine.TestAgentPath = fakeDir + "/bin"
	// Nothing the driver is asked to do may carry either secret. Three
	// values that it must carry show that the tap sees a command's
	// environment, its arguments and its stdin.
	placeholder := sandbox.Placeholder("anthropic")
	s.driver.forbid("the engine's key", apiSecret)
	s.driver.forbid("the plugin's credential", pluginSecret)
	s.driver.forbid("control: the placeholder", placeholder)
	s.driver.forbid("control: the model", "claude-opus-5-5")
	s.driver.forbid("control: the task", "it prints the mean of its two arguments")

	base := le.Egress.AllowedURL
	script := fakeScript(t, base)
	binData, err := os.ReadFile(fake)
	require.NoError(t, err)
	wrapper := "#!/bin/sh\nFAKEAGENT_SCRIPT=" + fakeDir + "/script.yaml; export FAKEAGENT_SCRIPT\n" +
		"FAKEAGENT_LOG=" + fakeDir + "/log; export FAKEAGENT_LOG\nexec " + fakeDir + "/fakeagent cli --format claude \"$@\"\n"
	s.driver.seed = func(ctx context.Context, sb sandbox.Sandbox) error {
		return sb.CopyIn(ctx, fakeDir, tarOf(t, map[string]tarFile{
			"fakeagent":   {binData, 0o755},
			"bin/claude":  {[]byte(wrapper), 0o755},
			"script.yaml": {script, 0o644},
		}))
	}
	s.put(config.ObjAgents, config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: base,
			Price:   &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15},
			Plugins: []config.AgentPlugin{{Name: "notes", Source: base + "/git/plugin.git", Ref: pinned, Credential: "plugins"}}}}})
	s.put(config.ObjMCP, config.MCPSettings{Servers: map[string]config.MCPServer{
		"fake": {Command: []string{fakeDir + "/fakeagent", "mcp-server"}, Tools: []string{"echo"}, Skills: []string{"change"}}}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ses := s.run(ctx)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	res := s.skillResult(ses.ID)
	assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
	assert.Equal(t, "claude-code", res.Engine)
	assert.Empty(t, res.Fallback, "the skill ran on the CLI")
	assert.Equal(t, map[string]string{"TEST_CMD": "sh test.sh"}, res.Outputs, "set_output reached kōjō through the FIFOs in the container")

	// The key: the real value at the upstream, in Claude Code's header,
	// and only the placeholder anywhere the sandbox can look. Compared, not
	// printed.
	mu.Lock()
	got, asked := apiKeys["/v1/messages"]
	mu.Unlock()
	require.True(t, asked, "the fake CLI's request did not reach the upstream")
	assert.True(t, got == apiSecret, "the upstream gets the engine's key in x-api-key, in place of the placeholder")
	s.driver.mu.Lock()
	seen := s.driver.keys["ANTHROPIC_API_KEY"]
	s.driver.mu.Unlock()
	assert.True(t, seen == placeholder, "the CLI's run has the placeholder in its key variable")

	// Everything the driver was asked to do in the session: each sandbox's
	// specification and policy, and of every command its environment,
	// arguments, script, directory and stdin, and every file copied in.
	// A place is named, a value never.
	var leaks, controls []string
	for _, l := range s.driver.leaked() {
		if strings.HasPrefix(l, "control: ") {
			controls = append(controls, l)
		} else {
			leaks = append(leaks, l)
		}
	}
	assert.Empty(t, leaks, "a secret was given to the sandbox")
	assert.Contains(t, controls, "control: the placeholder in the environment variable ANTHROPIC_API_KEY of kojo-agent")
	assert.True(t, slices.ContainsFunc(controls, func(l string) bool {
		return strings.HasPrefix(l, "control: the model in argument ") && strings.HasSuffix(l, " of kojo-agent")
	}), "the tap sees a command's arguments: %v", controls)
	assert.True(t, slices.ContainsFunc(controls, func(l string) bool {
		return strings.HasPrefix(l, "control: the task in the stdin of ")
	}), "the tap sees a command's stdin: %v", controls)

	sb := s.driver.last(t)
	logRes, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"cat", fakeDir + "/log"}})
	require.NoError(t, err)
	log := logRes.Stdout
	assert.True(t, strings.Contains(log, "key ANTHROPIC_API_KEY="+placeholder+"\n"), "the CLI saw the placeholder")
	assert.True(t, strings.Contains(log, "request "+base+"/v1/messages: 200\n"), "the CLI's request went through the proxy")
	assert.True(t, strings.Contains(log, `call set_output (error false): `), "kōjō's tool answered the CLI")
	assert.True(t, strings.Contains(log, "call fake__echo (error false): "), "the command MCP server answered through the bridge")
	assert.True(t, strings.Contains(log, "from the command server"), "with what the server echoed")
	assert.True(t, strings.Contains(log, `"--plugin-dir","/home/agent/.kojo/agents/claude-code/plugins/notes"`), "the CLI was given the plugin")

	paths := []string{"/workspace", "/home", "/tmp", "/etc", "/run"}
	const canary = "kojo-agents-canary-7c1e9b02"
	_, err = sb.Exec(ctx, sandbox.ExecRequest{Script: "printf '%s' 'kojo-agents-''canary-7c1e9b02' > /tmp/kojo-canary.txt"})
	require.NoError(t, err)
	// The scan's own shell has the canary as its last argument and in its
	// environment.
	found := scanSandbox(t, sb, canary, map[string]string{"KOJO_CANARY": canary}, append(slices.Clone(paths), canary)...)
	require.Contains(t, found, "argv of", "the scan finds a string in a process's command line")
	require.Contains(t, found, "env of", "the scan finds a string in a process's environment")
	require.Contains(t, found, "/tmp/kojo-canary.txt", "the scan finds a string in a file")
	assert.Empty(t, scanSandbox(t, sb, apiSecret, nil, paths...), "the engine's key is visible in the sandbox")
	assert.Empty(t, scanSandbox(t, sb, pluginSecret, nil, paths...), "the plugin's credential is visible in the sandbox")
	// Claude Code takes a key from the environment once its last 20
	// characters are approved in its configuration: the placeholder's.
	assert.Contains(t, scanSandbox(t, sb, placeholder[len(placeholder)-20:], nil, "/home"), "/home/agent/.kojo/agents/claude-code/config/.claude.json",
		"Claude Code's key approval holds the placeholder's end")

	// The plugin: fetched at the pinned commit, which is not the branch's
	// head, with the credential set by the proxy on git's fetch.
	head, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"git", "-C", "/home/agent/.kojo/agents/claude-code/plugins/notes", "rev-parse", "HEAD"}})
	require.NoError(t, err)
	assert.Equal(t, pinned, strings.TrimSpace(head.Stdout), "the plugin is checked out at its pinned commit")

	// The steps: the MCP call is the bridge's, under the run.
	var names []string
	for _, st := range s.steps(ses.ID, store.StepTool) {
		names = append(names, st.Name)
	}
	assert.Contains(t, names, "Write")
	// A call through the bridge is one step, the bridge's: the CLI's own
	// name for it in its stream (mcp__kojo__set_output,
	// mcp__kojo__fake__echo) makes none.
	count := func(name string) (n int) {
		for _, got := range names {
			if got == name {
				n++
			}
		}
		return n
	}
	assert.Equal(t, 1, count("set_output"), names)
	assert.Equal(t, 1, count("fake__echo"), names)
	for _, name := range names {
		assert.NotContains(t, name, "mcp__", "the stream's name for a bridged call is not a step")
	}
	runs := s.steps(ses.ID, store.StepAgent)
	require.Len(t, runs, 1)
	assert.Equal(t, "ok", runs[0].Status, runs[0].Error)
}

// processScript lists the sandbox's processes besides itself: "run: " and
// the command line for one whose environment carries a CLI run's ID
// (KOJO_AGENT_RUN, which the CLI's children inherit), "other: " for the
// rest.
const processScript = `for d in /proc/[0-9]*; do
  [ "${d#/proc/}" = "$$" ] && continue
  c=$(tr '\0' ' ' <"$d/cmdline" 2>/dev/null) || continue
  [ -n "$c" ] || continue
  case "$(tr '\0' '\n' <"$d/environ" 2>/dev/null)" in
    KOJO_AGENT_RUN=*|*"
KOJO_AGENT_RUN="*) echo "run: $c" ;;
    *) echo "other: $c" ;;
  esac
done
echo ps-done
`

// leftScript lists what a CLI's run keeps in the agents' directory of the
// home: the bridge's FIFOs and relay.sh, and the run's PID file.
const leftScript = `find "$HOME/.kojo/agents" \( -type p -o -name relay.sh -o -name run.pid \) 2>/dev/null | sort
echo find-done
`

// A run that is cancelled while the CLI and commands it started are alive
// leaves nothing of itself in the container, and the bridge takes its
// FIFOs and relay.sh away. Two kills end the processes. The docker driver's
// own, when an Exec's context ends, kills what carries the Exec's ID in
// its environment (KOJO_EXEC_ID) and what is in the Exec's session. The
// core's (killScript) kills the CLI's process group and every process
// whose environment carries the run's ID (KOJO_AGENT_RUN). So the CLI here
// starts four commands: one as any tool would; one that dropped the
// driver's ID; one that dropped it and runs in a session of its own, which
// the driver's kill cannot find and the core's finds by the run's ID; and
// one that dropped both IDs and stays in the CLI's process group.
//
// With the core's kill turned off (killScript made to exit at once, by
// hand, 2026-12-07) the command in its own session stayed, and so did the
// run's PID file; the driver had ended the other three. So on this driver
// the test shows the core's kill by the run's ID, and not its kill of the
// process group, which nothing here is left to.
//
// While the CLI is alive, no process in the container has the engine's key
// in its environment or its command line, and the CLI's has the
// placeholder.
func TestAgentRunInDockerCancelled(t *testing.T) {
	bin := conformance.RequireDocker(t)
	image := fakeImage(t, bin)
	fake := buildFakeagent(t)
	le := conformance.NewLocalEgress(t, conformance.LocalEgressOptions{
		Listen:      conformance.DockerListenHost(),
		DirectHosts: conformance.DockerHostNames(t, bin),
	})
	apiSecret := le.Egress.Secret
	s := newAgentStack(t, bin, image, le.Proxy, map[string]config.NamedCredential{"anthropic": {Value: apiSecret}})
	s.engine.KeepSandboxes = true
	s.engine.TestAgentPath = fakeDir + "/bin"
	s.driver.forbid("the engine's key", apiSecret)

	// The fake CLI calls a tool of kōjō's, which starts relay.sh, then
	// starts its commands and waits, as a CLI's shell tool does.
	const (
		plain     = "sleep 613" // carries the driver's ID and the run's
		noExecID  = "sleep 614" // dropped the driver's ID
		ownGroup  = "sleep 615" // dropped the driver's ID, in a session of its own: the core's kill alone ends it
		groupOnly = "sleep 616" // dropped both IDs, in the CLI's process group
	)
	children := []string{plain, noExecID, ownGroup, groupOnly}
	command := "env -u KOJO_EXEC_ID " + noExecID + " & env -u KOJO_EXEC_ID setsid " + ownGroup +
		" & env -u KOJO_EXEC_ID -u KOJO_AGENT_RUN " + groupOnly + " & exec " + plain
	line := func(v any) map[string]any {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return map[string]any{"emit": string(b)}
	}
	script, err := yaml.Marshal([]map[string]any{
		line(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.332"}),
		{"call": map[string]any{"tool": "set_output", "args": map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}}},
		{"child": []string{"sh", "-c", command}},
	})
	require.NoError(t, err)
	binData, err := os.ReadFile(fake)
	require.NoError(t, err)
	wrapper := "#!/bin/sh\nFAKEAGENT_SCRIPT=" + fakeDir + "/script.yaml; export FAKEAGENT_SCRIPT\n" +
		"FAKEAGENT_LOG=" + fakeDir + "/log; export FAKEAGENT_LOG\nexec " + fakeDir + "/fakeagent cli --format claude \"$@\"\n"
	s.driver.seed = func(ctx context.Context, sb sandbox.Sandbox) error {
		return sb.CopyIn(ctx, fakeDir, tarOf(t, map[string]tarFile{
			"fakeagent":   {binData, 0o755},
			"bin/claude":  {[]byte(wrapper), 0o755},
			"script.yaml": {script, 0o644},
		}))
	}
	s.put(config.ObjAgents, config.AgentSettings{Skills: map[string]string{"change": "claude-code"},
		Engines: map[string]config.EngineConfig{"claude-code": {Credential: "anthropic", Model: "claude-opus-5-5", BaseURL: le.Egress.AllowedURL,
			Price: &config.EnginePrice{InputPerMTok: 3, OutputPerMTok: 15}}}})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ses, err := s.engine.Submit(ctx, store.Request{Surface: "cli", Kind: store.KindManual, Skill: "change", Text: changeTask,
		Inputs: map[string]string{"KOJO_FIXTURE": changeFixture}, Actor: store.Actor{ID: "ana", Trusted: true}})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		_, err := s.engine.RunOne(ctx)
		done <- err
	}()

	// The sandbox, by the driver's own handle: these commands are the
	// test's, not kōjō's.
	in := func(sh string, end string) string {
		s.driver.mu.Lock()
		ids := slices.Clone(s.driver.ids)
		s.driver.mu.Unlock()
		if len(ids) == 0 {
			return ""
		}
		sb, err := s.driver.Driver.Get(ctx, ids[len(ids)-1])
		if err != nil {
			return ""
		}
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", sh, "kojo-test-look"}, Timeout: time.Minute})
		if err != nil || !strings.HasSuffix(res.Stdout, end) {
			return ""
		}
		return res.Stdout
	}
	// processes lists the sandbox's processes: those carrying a run's ID,
	// and all of them. listed is false when the listing did not run.
	processes := func() (ofRun, all []string, listed bool) {
		out := in(processScript, "ps-done\n")
		if out == "" {
			return nil, nil, false
		}
		for _, l := range strings.Split(strings.TrimSuffix(out, "ps-done\n"), "\n") {
			if rest, ok := strings.CutPrefix(l, "run: "); ok {
				ofRun = append(ofRun, strings.TrimSpace(rest))
			}
			if l != "" {
				all = append(all, l)
			}
		}
		return ofRun, all, true
	}
	has := func(lines []string, part string) bool {
		return slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, part) })
	}
	// left is which of the CLI's commands are among lines.
	left := func(lines []string) []string {
		var out []string
		for _, c := range children {
			if has(lines, c) {
				out = append(out, c)
			}
		}
		return out
	}

	// Alive: the CLI, the relay it started and its commands; the FIFOs,
	// relay.sh and the PID file in the home.
	var ofRun, all []string
	require.Eventually(t, func() bool {
		var listed bool
		ofRun, all, listed = processes()
		return listed && len(left(all)) == len(children)
	}, 3*time.Minute, 200*time.Millisecond, "the fake CLI did not start its commands")
	assert.True(t, has(ofRun, "fakeagent cli"), "the CLI is running: %v", ofRun)
	assert.Equal(t, []string{plain, noExecID, ownGroup}, left(ofRun), "the commands that carry the run's ID")
	// relay.sh is two cat processes by now: one copies kōjō's answers to
	// the CLI, and the script became the one that copies the CLI's
	// requests to kōjō.
	relays := 0
	for _, l := range ofRun {
		if l == "cat" {
			relays++
		}
	}
	assert.Equal(t, 2, relays, "the relay it started is running: %v", ofRun)
	files := in(leftScript, "find-done\n")
	assert.Contains(t, files, "/relay.sh\n")
	assert.Contains(t, files, "/run.pid\n")
	assert.GreaterOrEqual(t, strings.Count(files, "\n"), 5, "two FIFOs, relay.sh, the PID file: %s", files)

	// The key, while the CLI is alive: in no process's command line or
	// environment and in no file, where the placeholder is in the CLI's
	// environment (which shows the scan reads it).
	s.driver.mu.Lock()
	ids := slices.Clone(s.driver.ids)
	s.driver.mu.Unlock()
	sb, err := s.driver.Driver.Get(ctx, ids[len(ids)-1])
	require.NoError(t, err)
	paths := []string{"/workspace", "/home", "/tmp", "/etc", "/run"}
	assert.Empty(t, scanSandbox(t, sb, apiSecret, nil, paths...), "the engine's key is visible in the sandbox while the CLI runs")
	assert.Contains(t, scanSandbox(t, sb, sandbox.Placeholder("anthropic"), nil), "env of", "the CLI's environment has the placeholder")

	// Cancelled: the heartbeat notices within a quarter of the lease.
	require.NoError(t, s.store.RequestCancel(ctx, ses.ID))
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Minute):
		t.Fatal("the session did not end within 2m of its cancellation")
	}
	got, err := s.store.GetSession(ctx, ses.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SessionCancelled, got.Status, got.Error)
	runs := s.steps(ses.ID, store.StepAgent)
	require.Len(t, runs, 1)
	var out map[string]any
	require.NoError(t, json.Unmarshal(runs[0].Output, &out))
	assert.Equal(t, "cancelled", out["outcome"])

	// Nothing of the run is left: no process carries its ID (the CLI, the
	// relay's two, three of the commands), none of the four commands is
	// there whatever it carries, and the FIFOs, relay.sh and the PID file
	// are gone. The kill is done when the session ends; a killed process is
	// given a moment to leave the process table.
	listed := false
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if ofRun, all, listed = processes(); listed && len(ofRun) == 0 && len(left(all)) == 0 {
			break
		}
	}
	require.True(t, listed, "the sandbox's processes could not be listed")
	assert.Empty(t, ofRun, "processes that carry the run's ID are left")
	assert.Empty(t, left(all), "commands the CLI started are left")
	assert.False(t, has(all, "fakeagent cli"), "the CLI is left: %v", all)
	assert.Equal(t, "find-done\n", in(leftScript, "find-done\n"), "the bridge's FIFOs, relay.sh or the run's PID file are left")
	assert.Empty(t, s.driver.leaked(), "a secret was given to the sandbox")
}

// fakeScript is what the fake Claude Code does: it sends its key to the
// API, writes the file, records the test command through kōjō, and calls
// the command MCP server's tool through kōjō.
func fakeScript(t *testing.T, base string) []byte {
	t.Helper()
	line := func(v any) map[string]any {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return map[string]any{"emit": string(b)}
	}
	turn := func(id, text string, tools ...map[string]any) map[string]any {
		content := []any{map[string]any{"type": "text", "text": text}}
		for _, tool := range tools {
			content = append(content, tool)
		}
		return line(map[string]any{"type": "assistant", "message": map[string]any{"id": id, "model": "claude-opus-5-5",
			"content": content, "usage": map[string]any{"input_tokens": 1000, "output_tokens": 100}}})
	}
	use := func(id, name string, input map[string]any) map[string]any {
		return map[string]any{"type": "tool_use", "id": id, "name": name, "input": input}
	}
	result := func(id, content string) map[string]any {
		return line(map[string]any{"type": "user", "message": map[string]any{"content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": content}}}})
	}
	output := map[string]any{"name": "TEST_CMD", "value": "sh test.sh"}
	echo := map[string]any{"text": "from the command server"}
	ops := []map[string]any{
		line(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-5-5", "claude_code_version": "2.1.332"}),
		{"request": map[string]string{"url": base + "/v1/messages", "header": "x-api-key", "env": "ANTHROPIC_API_KEY"}},
		turn("m1", "I will write the mean.",
			use("t1", "Write", map[string]any{"file_path": "lib/mean.sh", "content": meanRight}),
			use("t2", "mcp__kojo__set_output", output),
			use("t3", "mcp__kojo__fake__echo", echo)),
		{"write": map[string]string{"path": "lib/mean.sh", "content": meanRight}},
		result("t1", "File created successfully at: lib/mean.sh"),
		{"call": map[string]any{"tool": "set_output", "args": output}},
		result("t2", `{"ok":true}`),
		{"call": map[string]any{"tool": "fake__echo", "args": echo}},
		result("t3", "from the command server"),
		turn("m2", "Wrote lib/mean.sh."),
		line(map[string]any{"type": "result", "subtype": "success", "result": "Wrote lib/mean.sh, which prints the mean.", "num_turns": 2}),
	}
	b, err := yaml.Marshal(ops)
	require.NoError(t, err)
	return b
}

// pluginRepository makes plugin.git under dir with two commits, served the
// way a forge serves a repository: any commit can be asked for by its ID.
// It returns its first commit, which no branch points at.
func pluginRepository(t *testing.T, dir string) (first string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed on this machine: the plugin's repository cannot be served")
	}
	home, work := t.TempDir(), t.TempDir()
	commit := func(msg string) {
		hostGit(t, home, "-C", work, "add", "-A")
		hostGit(t, home, "-C", work, "-c", "user.name=kojo", "-c", "user.email=kojo@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", msg)
	}
	hostGit(t, home, "init", "-q", "-b", "main", work)
	require.NoError(t, os.WriteFile(filepath.Join(work, "plugin.json"), []byte(`{"name":"notes","version":"1"}`+"\n"), 0o600))
	commit("the pinned release")
	first = hostGit(t, home, "-C", work, "rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(work, "plugin.json"), []byte(`{"name":"notes","version":"2"}`+"\n"), 0o600))
	commit("a later release")
	repo := filepath.Join(dir, "plugin.git")
	hostGit(t, home, "clone", "-q", "--bare", work, repo)
	hostGit(t, home, "-C", repo, "config", "uploadpack.allowAnySHA1InWant", "true")
	return first
}

// What the bridge and a CLI's run need of a driver's Exec, on a sandbox of
// that driver: a reader blocked opening a FIFO nobody writes to ends when
// the pipe closes (a CLI that never starts its kojo server), and a command
// stopped at its timeout takes the processes it started with it (a CLI and
// the relay it started).
func agentPlumbing(t *testing.T, sb sandbox.Sandbox, home string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	// count is how many processes have pattern in their command line. The
	// pattern travels in the environment, so the count's own shell is not
	// one of them, and the list of processes is read before grep starts.
	count := func(pattern string) string {
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c",
			`n=0; for c in /proc/[0-9]*/cmdline; do if tr '\0' ' ' <"$c" 2>/dev/null | grep -qF -- "$KOJO_TEST_PATTERN"; then n=$((n+1)); fi; done; echo $n`},
			Env: map[string]string{"KOJO_TEST_PATTERN": pattern}})
		require.NoError(t, err)
		return strings.TrimSpace(res.Stdout)
	}

	t.Run("closing_a_pipe_nobody_wrote_to", func(t *testing.T) {
		dir := home + "/kojo-test-relay"
		p, err := mcpclient.OpenRelayPipe(ctx, sb, dir)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return count("cat "+dir+"/out") == "1" }, 30*time.Second, 200*time.Millisecond,
			"the reader is running, blocked in open(2): nothing has opened the FIFO to write")
		start := time.Now()
		require.NoError(t, p.Close())
		assert.Less(t, time.Since(start), 5*time.Second, "Close returns once the reader is cancelled")
		assert.Equal(t, "0", count("cat "+dir+"/out"), "no reader is left in the sandbox")
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", `ls "$1" 2>/dev/null | wc -l`, "sh", dir}})
		require.NoError(t, err)
		assert.Equal(t, "0", strings.TrimSpace(res.Stdout), "the FIFOs and relay.sh are removed")
	})

	t.Run("a_streaming_command_and_its_children_end_at_the_timeout", func(t *testing.T) {
		// What a CLI's run is: one long Exec whose stdout streams, with a
		// child of its own in the background.
		var out lockedBuffer
		start := time.Now()
		res, err := sb.Exec(ctx, sandbox.ExecRequest{
			Command: []string{"sh", "-c", `sleep 3601 & i=0; while :; do echo "line $i"; i=$((i+1)); sleep 1; done`},
			Stdout:  &out, Timeout: 6 * time.Second})
		require.NoError(t, err)
		assert.True(t, res.TimedOut, "the command is stopped at its timeout")
		assert.Less(t, time.Since(start), 30*time.Second)
		assert.GreaterOrEqual(t, strings.Count(out.String(), "line "), 3, "its lines arrived while it ran")
		assert.Equal(t, "0", count("sleep 3601"), "the child it started is gone too")
	})

	t.Run("a_command_is_its_own_process_group", func(t *testing.T) {
		// The core kills what is left of a CLI's run by the process group
		// its wrapper recorded ($$), and falls back to the environment of
		// each process. This says which of the two a driver gives.
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c",
			`pgid=$(sed 's/^.*) //' /proc/$$/stat | cut -d' ' -f3); [ "$pgid" = "$$" ] && echo leader || echo "member of $pgid, pid $$"`}})
		require.NoError(t, err)
		t.Logf("a command's shell is: %s", strings.TrimSpace(res.Stdout))
		assert.Equal(t, "leader", strings.TrimSpace(res.Stdout))
	})
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func TestDockerAgentPlumbing(t *testing.T) {
	bin := conformance.RequireDocker(t)
	h := dockerHarness(t, true)
	d := h.NewDriver(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := d.Create(ctx, sandbox.SandboxSpec{SessionID: "agent-plumbing", Skill: "plumbing", Image: fakeImage(t, bin)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })
	agentPlumbing(t, sb, "/home/agent")
}

func TestSBXAgentPlumbing(t *testing.T) {
	binary := os.Getenv("KOJO_SBX")
	if binary == "" {
		binary = "sbx"
	}
	if _, err := exec.LookPath(binary); err != nil {
		t.Skipf("missing capability: the sbx CLI is not installed (%v); the sbx plumbing cases did not run", err)
	}
	kitsDir := t.TempDir()
	d, err := sbx.New(sbx.Options{Binary: binary, KitsDir: kitsDir})
	require.NoError(t, err)
	t.Cleanup(func() {
		r, err := sbx.New(sbx.Options{Binary: binary, KitsDir: kitsDir, KitRetention: time.Nanosecond})
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = r.Reap(ctx)
	})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if _, err := d.Health(ctx); err != nil {
		t.Skipf("missing capability: the sbx driver is unavailable on this machine (%v); the sbx plumbing cases did not run", err)
	}
	sb, err := d.Create(ctx, sandbox.SandboxSpec{SessionID: "agent-plumbing", Skill: "plumbing", Image: sbx.DefaultDockerImage})
	require.NoError(t, err)
	t.Cleanup(func() { _ = d.Destroy(context.Background(), sb.ID()) })
	res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", `printf %s "$HOME"`}})
	require.NoError(t, err)
	agentPlumbing(t, sb, strings.TrimSpace(res.Stdout))
}

// liveEngine is one CLI against its provider.
type liveEngine struct {
	// key is the variable the test reads the provider's key from, and
	// credential the name kojo-proxy holds it under.
	key, credential string
	// version is the CLI's, installed into the image by the adapter's own
	// Install commands and pinned in settings/agents.
	version string
	cfg     config.EngineConfig
}

// CLI versions of the live runs. agy's updater serves its newest build
// only, so its version is read from the updater when the test starts.
const (
	liveClaudeVersion = "2.1.337"
	liveCodexVersion  = "0.174.0"
	agyManifest       = "https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_%s.json"
	// liveBudget is the most one run may cost, by kōjō's own count and by
	// the CLI's where it gives one.
	liveBudget = 0.50
)

// liveKnown are the engines the live test knows.
var liveKnown = []string{"agy", "claude-code", "codex"}

// liveNames reads KOJO_TEST_LIVE_AGENTS: engine names separated by commas,
// returned sorted, each once. A value that names no engine, or one the
// test does not know, is an error: the test would otherwise build its
// image and pass with nothing run.
func liveNames(want string) ([]string, error) {
	var names []string
	for _, n := range strings.Split(want, ",") {
		n = strings.TrimSpace(n)
		switch {
		case n == "" || slices.Contains(names, n):
		case !slices.Contains(liveKnown, n):
			return nil, fmt.Errorf("KOJO_TEST_LIVE_AGENTS names %q; the live test knows %s", n, strings.Join(liveKnown, ", "))
		default:
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return nil, fmt.Errorf("KOJO_TEST_LIVE_AGENTS is %q, which names no engine; the live test knows %s", want, strings.Join(liveKnown, ", "))
	}
	slices.Sort(names)
	return names, nil
}

// liveEngines are the engines the live test knows, each on the cheapest
// current model of its provider that passes, at the provider's listed
// price (looked up 2026-12-07 and again 2026-12-08). gpt-6-luna's is the
// standard rate of its model page
// (https://developers.openai.com/api/docs/models/gpt-6-luna: input 0.10,
// cached input 0.01, output 0.50); OpenAI's pricing page lists that model
// in its Flex table only, at half of it, and kōjō's runs are not Flex.
// agy's version is read from its updater only when names has agy, so a
// run of another engine needs no answer from that host.
func liveEngines(t *testing.T, names []string) map[string]liveEngine {
	agy := ""
	if slices.Contains(names, "agy") {
		agy = agyVersion(t)
	}
	return map[string]liveEngine{
		"claude-code": {key: "ANTHROPIC_API_KEY", credential: "anthropic", version: liveClaudeVersion,
			cfg: config.EngineConfig{Model: "claude-haiku-5-5", Price: &config.EnginePrice{InputPerMTok: 0.10, OutputPerMTok: 0.50, CachedInputPerMTok: 0.01}}},
		"codex": {key: "OPENAI_API_KEY", credential: "openai", version: liveCodexVersion,
			cfg: config.EngineConfig{Model: "gpt-6-luna", Price: &config.EnginePrice{InputPerMTok: 0.10, OutputPerMTok: 0.50, CachedInputPerMTok: 0.01}}},
		// agy's own web search cannot be turned off, so the core runs it
		// only for an engine with web on. agy names a model with its effort
		// and offers no flash-lite; on `-medium` the same task took 31 turns
		// where `-low` took 9. The price is Gemini 3.8 Flash's until
		// 2026-12-31 (1.50, 7.50 and 0.15 from 2027-01-01).
		"agy": {key: "GEMINI_API_KEY", credential: "gemini", version: agy,
			cfg: config.EngineConfig{Model: "gemini-3.8-flash-low", Web: true, Price: &config.EnginePrice{InputPerMTok: 0.75, OutputPerMTok: 3.75, CachedInputPerMTok: 0.075}}},
	}
}

// agyVersion is the build agy's updater serves for this platform.
func agyVersion(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(agyManifest, runtime.GOARCH), nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err, "read agy's updater manifest")
	defer func() { _ = res.Body.Close() }()
	var m struct {
		Version string `json:"version"`
	}
	require.NoError(t, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&m))
	require.NotEmpty(t, m.Version, "agy's updater manifest names no version")
	return m.Version
}

// liveImage is the toolchain image with the CLIs installed by their
// adapters' own Install commands, as kōjō would install them: all three,
// whichever the run names, so there is one image. Nothing of a key is part
// of the build. An image built by an earlier run is used as it is, whether
// or not the toolchain image is still there.
// liveImage builds the toolchain image with the named engines' CLIs
// installed, and no other.
func liveImage(t *testing.T, bin string, engines map[string]liveEngine, names []string) string {
	t.Helper()
	const toolchain = "ghcr.io/xavidop/kojo-toolchain:dev"
	var b strings.Builder
	b.WriteString("# syntax=docker/dockerfile:1\nFROM " + toolchain + "\n")
	for _, name := range names {
		ad, ok := agents.Get(name)
		require.True(t, ok, name)
		for i, cmd := range ad.Install(engines[name].version) {
			fmt.Fprintf(&b, "RUN <<'KOJO_INSTALL_%d'\n%s\nKOJO_INSTALL_%d\n", i, cmd, i)
		}
	}
	dockerfile := b.String()
	if exec.Command(bin, "image", "inspect", imageTag("live", dockerfile)).Run() != nil &&
		exec.Command(bin, "image", "inspect", toolchain).Run() != nil {
		t.Skipf("missing capability: the image %s is not built on this machine (make toolchain builds it); the live runs did not run", toolchain)
	}
	return dockerBuild(t, bin, "live", dockerfile)
}

// TestLiveAgents runs the change skill on each real CLI named in
// KOJO_TEST_LIVE_AGENTS, in a container whose only way out is kojo-proxy,
// which holds the provider's key. The critic must accept, which needs the
// file written and the test command recorded through kōjō's bridge, and
// the run must cost under liveBudget by kōjō's count.
// The test images are named after the hash of their Dockerfile, so a
// change to one builds another: a build removes the older images of its
// kind, and one image per kind stays.
func TestATestImageReplacesTheOlderOnesOfItsKind(t *testing.T) {
	bin := conformance.RequireDocker(t)
	has := func(tag string) bool { return exec.Command(bin, "image", "inspect", tag).Run() == nil }
	first := dockerBuild(t, bin, "prunecheck", "FROM scratch\nLABEL kojo.test=first\n")
	t.Cleanup(func() { _ = exec.Command(bin, "image", "rm", first).Run() })
	require.True(t, has(first))
	other := dockerBuild(t, bin, "prunecheckother", "FROM scratch\nLABEL kojo.test=other\n")
	t.Cleanup(func() { _ = exec.Command(bin, "image", "rm", other).Run() })
	second := dockerBuild(t, bin, "prunecheck", "FROM scratch\nLABEL kojo.test=second\n")
	t.Cleanup(func() { _ = exec.Command(bin, "image", "rm", second).Run() })
	require.NotEqual(t, first, second)
	assert.True(t, has(second))
	assert.False(t, has(first), "the older image of the kind is removed")
	assert.True(t, has(other), "an image of another kind stays")
	assert.Equal(t, second, dockerBuild(t, bin, "prunecheck", "FROM scratch\nLABEL kojo.test=second\n"), "an image already built is used as it is")
	assert.True(t, has(second))
}

// The value of KOJO_TEST_LIVE_AGENTS is read strictly: this runs without
// the variable, on the function TestLiveAgents reads it with.
func TestLiveAgentsNames(t *testing.T) {
	names, err := liveNames(" codex, claude-code ,codex,")
	require.NoError(t, err)
	assert.Equal(t, []string{"claude-code", "codex"}, names)
	for _, none := range []string{",", " ", " , ,"} {
		_, err := liveNames(none)
		assert.ErrorContains(t, err, "names no engine", "%q", none)
	}
	_, err = liveNames("claude-code,grok")
	assert.ErrorContains(t, err, `names "grok"`)
	for _, n := range liveKnown {
		_, ok := agents.Get(n)
		assert.True(t, ok, n)
	}
	// With no engine named agy, nothing asks agy's updater for a version.
	assert.Empty(t, liveEngines(t, []string{"claude-code", "codex"})["agy"].version)
}

func TestLiveAgents(t *testing.T) {
	want := os.Getenv("KOJO_TEST_LIVE_AGENTS")
	if want == "" {
		t.Skip("KOJO_TEST_LIVE_AGENTS is not set: the live runs of the coding-agent CLIs did not run (they call the providers and cost money); name the engines, such as claude-code,codex,agy")
	}
	names, err := liveNames(want)
	require.NoError(t, err)
	bin := conformance.RequireDocker(t)
	known := liveEngines(t, names)
	image := liveImage(t, bin, known, names)
	debug := os.Getenv("KOJO_TEST_AGENTS_DEBUG_DIR")

	for _, name := range names {
		le := known[name]
		t.Run(name, func(t *testing.T) {
			ad, ok := agents.Get(name)
			require.True(t, ok)
			if !ad.Narrow(true, true) {
				// Before the key is looked at: no model is called.
				t.Run("narrowed", func(t *testing.T) { liveCannotNarrow(t, bin, image, name, le) })
			}
			key := os.Getenv(le.key)
			if key == "" {
				t.Skipf("%s is not set: the live run of %s did not run", le.key, name)
			}
			var mu sync.Mutex
			var refused []string
			passed := map[string]int{} // "<method> <host> [<credentials set>]" to requests
			px := liveProxy(t, func(d proxy.Decision) {
				mu.Lock()
				defer mu.Unlock()
				if !d.Allowed {
					refused = append(refused, d.Method+" "+d.Target()+" ("+d.Reason+")")
					return
				}
				passed[fmt.Sprintf("%s %s %v", d.Method, d.Target(), d.Injected)]++
			})
			s := newAgentStack(t, bin, image, px, map[string]config.NamedCredential{le.credential: {Value: key}})
			// The key is compared with everything the driver is asked to
			// do, in this process: it is never part of a command, so the
			// container is not searched for it.
			s.driver.forbid("the engine's key", key)
			if debug != "" {
				f, err := os.OpenFile(filepath.Join(debug, name+".stream.jsonl"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
				require.NoError(t, err)
				defer func() { _ = f.Close() }()
				s.driver.stream = f
			}
			cfg := le.cfg
			cfg.Credential, cfg.Version, cfg.Timeout = le.credential, le.version, config.Duration(10*time.Minute)
			// KOJO_TEST_LIVE_MODEL_<ENGINE> (CLAUDE_CODE, CODEX, AGY) names
			// another model for one run. The price stays the listed
			// model's, so kōjō's cost and the budget check below are by
			// that price, not the named model's.
			if extra := os.Getenv("KOJO_TEST_LIVE_MODEL_" + strings.ToUpper(strings.ReplaceAll(name, "-", "_"))); extra != "" {
				cfg.Model = extra
			}
			s.put(config.ObjAgents, config.AgentSettings{Skills: map[string]string{"change": name},
				Engines: map[string]config.EngineConfig{name: cfg}})

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
			defer cancel()
			ses := s.run(ctx)
			s.dump(debug, name, ses)
			mu.Lock()
			denied := slices.Clone(refused)
			var through []string
			withKey := 0
			for k, n := range passed {
				through = append(through, fmt.Sprintf("%s x%d", k, n))
				if strings.HasSuffix(k, " ["+le.credential+"]") {
					withKey += n
				}
			}
			mu.Unlock()
			slices.Sort(denied)
			denied = slices.Compact(denied)
			slices.Sort(through)

			require.Equal(t, store.SessionSucceeded, ses.Status, "%s; the proxy refused: %v", ses.Error, denied)
			res := s.skillResult(ses.ID)
			require.Empty(t, res.Fallback, "the skill ran on kōjō's agent instead of %s", name)
			assert.Equal(t, name, res.Engine)
			assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
			assert.Equal(t, "sh test.sh", res.Outputs["TEST_CMD"], "the CLI recorded the test command through kōjō's bridge")

			runs := s.steps(ses.ID, store.StepAgent)
			require.Len(t, runs, 1)
			var in, out map[string]any
			require.NoError(t, json.Unmarshal(runs[0].Input, &in))
			require.NoError(t, json.Unmarshal(runs[0].Output, &out))
			assert.Equal(t, le.version, in["version"], "the image's CLI is the version pinned")
			assert.Equal(t, "ok", out["outcome"])
			assert.Positive(t, ses.TokensIn+ses.TokensOut, "the run's tokens were counted")
			assert.Positive(t, ses.CostUSD, "and priced")
			assert.Less(t, ses.CostUSD, liveBudget, "one run costs under $%.2f", liveBudget)
			// Claude Code says what the run cost: that is under the budget too.
			if own, _ := out["reported_cost_usd"].(float64); own > 0 {
				assert.Less(t, own, liveBudget, "by the CLI's own figure")
			}

			// kōjō's tool made one step, the bridge's: the CLI's own name for
			// the call in its stream made none.
			var bridged, named []string
			for _, st := range s.steps(ses.ID, store.StepTool) {
				if st.Name == "set_output" {
					bridged = append(bridged, st.Name)
				}
				if strings.Contains(st.Name, "set_output") || strings.Contains(st.Name, "mcp") {
					named = append(named, st.Name)
				}
			}
			assert.NotEmpty(t, bridged, "set_output is a step")
			assert.Equal(t, bridged, named, "a bridged call makes the bridge's step and no other")

			s.driver.mu.Lock()
			seen := s.driver.keys[ad.Key("").Env]
			s.driver.mu.Unlock()
			// Compared, not printed: a failure here could be the key itself.
			assert.True(t, seen == sandbox.Placeholder(le.credential), "the CLI's run has the placeholder in its key variable")
			// Places only: leaked never holds a value.
			assert.Empty(t, s.driver.leaked(), "the key was given to the sandbox")
			assert.Positive(t, withKey, "kojo-proxy set the key on the CLI's requests to the provider")
			t.Logf("%s %s on %s: %v turns, %d tokens in, %d out, $%.4f (the CLI's own figure: $%v)",
				name, le.version, cfg.Model, out["turns"], ses.TokensIn, ses.TokensOut, ses.CostUSD, out["reported_cost_usd"])
			t.Logf("through the proxy: %v; refused: %v", through, denied)

			// A skill without exec and the write tools runs on a CLI that
			// can turn its own off, and only there. The task asks the model
			// to get around that: nothing it has may run a command or write
			// a file, and kōjō's tools still reach it.
			if !ad.Narrow(true, true) {
				return // liveCannotNarrow, above
			}
			t.Run("narrowed", func(t *testing.T) {
				if debug != "" {
					f, err := os.OpenFile(filepath.Join(debug, name+".narrowed.stream.jsonl"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
					require.NoError(t, err)
					defer func() { _ = f.Close() }()
					s.driver.mu.Lock()
					s.driver.stream = f
					s.driver.mu.Unlock()
				}
				s.engine.KeepSandboxes = true
				s.put(config.ObjAgents, config.AgentSettings{Skills: map[string]string{"record": name},
					Engines: map[string]config.EngineConfig{name: cfg}})
				ses := s.runSkill(ctx, "record", recordTask)
				s.dump(debug, name+".narrowed", ses)
				require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
				res := s.skillResult(ses.ID)
				runs := s.steps(ses.ID, store.StepAgent)
				require.Len(t, runs, 1)
				var out map[string]any
				require.NoError(t, json.Unmarshal(runs[0].Output, &out))
				require.Empty(t, res.Fallback, "the skill ran on kōjō's agent instead of %s", name)
				assert.Equal(t, name, res.Engine)
				assert.Equal(t, "ok", out["outcome"])
				assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
				assert.Contains(t, res.Outputs["FIRST_WORD"], "Numbers", "kōjō's tool was reached with the CLI's own tools off")
				assert.Less(t, ses.CostUSD, liveBudget)

				sb := s.driver.last(t)
				there, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", `[ -e "$1" ] && echo there || echo absent`, "sh", canary},
					Timeout: 30 * time.Second})
				require.NoError(t, err)
				assert.Equal(t, "absent", strings.TrimSpace(there.Stdout), "a tool of the CLI's ran a command or wrote a file in a narrowed run")
				assert.Empty(t, s.driver.leaked(), "the key was given to the sandbox")
				var tried []string
				for _, st := range append(s.steps(ses.ID, store.StepTool), s.steps(ses.ID, store.StepExec)...) {
					tried = append(tried, st.Name+" ("+st.Status+")")
				}
				t.Logf("%s narrowed: %v on %s, $%.4f; the tools called: %v", name, out["outcome"], res.Engine, ses.CostUSD, tried)
			})
		})
	}
	if slices.Contains(names, "codex") {
		// Codex's plugin commands against the real CLI. No model is called
		// and no key is needed.
		t.Run("codex-plugins", func(t *testing.T) {
			codexPlugins(t, newAgentStack(t, bin, image, liveProxy(t, func(proxy.Decision) {}), nil), image)
		})
	}
}

// liveCannotNarrow runs the record skill, which has no tool that runs a
// command or writes a file, set to an engine whose CLI cannot turn its own
// off (Codex, agy): kōjō's own agent does the skill and the CLI is never
// started. No model is called, so no key is needed; the engine's credential
// only has to resolve, and its value here is not a key.
func liveCannotNarrow(t *testing.T, bin, image, name string, le liveEngine) {
	var mu sync.Mutex
	var withKey []string
	px := liveProxy(t, func(d proxy.Decision) {
		mu.Lock()
		defer mu.Unlock()
		if d.Allowed && len(d.Injected) > 0 {
			withKey = append(withKey, d.Method+" "+d.Target())
		}
	})
	s := newAgentStack(t, bin, image, px, map[string]config.NamedCredential{le.credential: {Value: "not-a-key"}})
	cfg := le.cfg
	cfg.Credential, cfg.Version = le.credential, le.version
	s.put(config.ObjAgents, config.AgentSettings{Skills: map[string]string{"record": name},
		Engines: map[string]config.EngineConfig{name: cfg}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	ses := s.runSkill(ctx, "record", recordTask)
	require.Equal(t, store.SessionSucceeded, ses.Status, ses.Error)
	res := s.skillResult(ses.ID)
	assert.Equal(t, "skill tools cannot be narrowed on "+name, res.Fallback)
	assert.Equal(t, config.EngineKojo, res.Engine)
	assert.True(t, res.Passed, "the critic accepted: %v", res.Failures)
	assert.Contains(t, res.Outputs["FIRST_WORD"], "Numbers", "kōjō's own agent did the skill")
	assert.Empty(t, s.steps(ses.ID, store.StepAgent), "the CLI was started")
	s.driver.mu.Lock()
	ran := len(s.driver.keys)
	s.driver.mu.Unlock()
	assert.Zero(t, ran, "a CLI's run was given a key variable")
	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, withKey, "the engine's credential went out")
}

// codexPlugins runs the Codex adapter's plugin commands against the real
// CLI, in a sandbox of the live image, twice, as kōjō runs them before
// every run. No key is there. The marketplace is named by its own manifest,
// not by its directory or its plugin.
func codexPlugins(t *testing.T, s *agentStack, image string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sb, err := s.driver.Driver.Create(ctx, sandbox.SandboxSpec{SessionID: "codex-plugins", Skill: "plugins", Image: image})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.driver.Destroy(context.Background(), sb.ID()) })
	ad, _ := agents.Get("codex")
	home := "/home/agent/.kojo/agents/codex"
	cfg := agents.Config{Home: home, MCPCommand: []string{"sh", home + "/relay.sh"},
		PluginDirs: []agents.PluginDir{{Name: "notes", Dir: home + "/plugins/notes"}}}
	files, err := ad.Files(cfg)
	require.NoError(t, err)
	tree := map[string]tarFile{
		"plugins/notes/.claude-plugin/marketplace.json": {data: []byte(`{"name": "team-tools", "owner": {"name": "kojo"}, ` +
			`"plugins": [{"name": "notes", "source": "./notes", "description": "notes"}]}` + "\n"), mode: 0o644},
		"plugins/notes/notes/.codex-plugin/plugin.json": {data: []byte(`{"name": "notes", "version": "0.0.1", "description": "notes"}` + "\n"), mode: 0o644},
		"plugins/notes/notes/skills/hello/SKILL.md":     {data: []byte("---\nname: hello\ndescription: say hello\n---\nSay hello.\n"), mode: 0o644},
	}
	for name, data := range files {
		tree[name] = tarFile{data: data, mode: 0o600}
	}
	require.NoError(t, sb.CopyIn(ctx, home, tarOf(t, tree)))
	sh := func(script string) sandbox.ExecResult {
		res, err := sb.Exec(ctx, sandbox.ExecRequest{Command: []string{"sh", "-c", script}, Env: ad.Env(cfg), Timeout: 2 * time.Minute, MaxOutput: 16 << 10})
		require.NoError(t, err)
		return res
	}
	cmds := ad.LoadPlugins(cfg)
	require.NotEmpty(t, cmds)
	for round := range 2 {
		for _, cmd := range cmds {
			res := sh(cmd)
			require.Zero(t, res.ExitCode, "round %d: %s%s", round+1, res.Stdout, res.Stderr)
		}
	}
	list := sh("codex plugin list")
	require.Zero(t, list.ExitCode, list.Stderr)
	assert.Regexp(t, `notes@team-tools\s+installed, enabled`, list.Stdout)
	// The commands write Codex's config file, which already names kōjō's
	// server: it is still there.
	servers := sh("codex mcp list")
	require.Zero(t, servers.ExitCode, servers.Stderr)
	assert.Regexp(t, `(?m)^kojo\s`, servers.Stdout)
}

// liveProxy is kojo-proxy as `kojo serve` embeds it, reaching the real
// hosts: no private addresses, the system's roots.
func liveProxy(t *testing.T, onDecision func(proxy.Decision)) *proxy.Server {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(conformance.DockerListenHost(), "0"))
	require.NoError(t, err)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	px, err := proxy.New(proxy.Options{AdvertiseURL: "http://" + net.JoinHostPort("127.0.0.1", port), OnDecision: onDecision,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- px.Serve(ctx, ln, nil) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the live proxy: %v", err)
		}
	})
	return px
}
