package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/xavidop/kojo/internal/proxy"
	"github.com/xavidop/kojo/internal/sandbox"
)

// k8sSandbox is one claimed sandbox.
type k8sSandbox struct {
	d  *Driver
	id string
	// proxyURL is the proxy address without userinfo.
	proxyURL string

	mu   sync.Mutex
	meta claimInput
	// pod is the name of the claimed pod, once known.
	pod string
}

var _ sandbox.Sandbox = (*k8sSandbox)(nil)

// attach builds the sandbox handle for a claim.
func (d *Driver) attach(meta claimInput, proxyURL string) *k8sSandbox {
	return &k8sSandbox{d: d, id: meta.ID, proxyURL: proxyURL, meta: meta}
}

// claimMeta reads back what newClaim stored on a claim.
func claimMeta(claim *unstructured.Unstructured) claimInput {
	ann := claim.GetAnnotations()
	meta := claimInput{
		ID:        claim.GetName(),
		SessionID: ann[annSessionID],
		Skill:     claim.GetLabels()[LabelSkill],
		Token:     ann[annProxyToken],
		Workspace: ann[annWorkspace],
	}
	if meta.Workspace == "" {
		meta.Workspace = sandbox.WorkspacePath
	}
	_ = json.Unmarshal([]byte(ann[annEnv]), &meta.Env)
	if names := ann[annCredentials]; names != "" {
		meta.Credentials = strings.Split(names, ",")
	}
	meta.WarmPool, _, _ = unstructured.NestedString(claim.Object, "spec", "warmPoolRef", "name")
	return meta
}

// ID returns the name of the sandbox's SandboxClaim.
func (s *k8sSandbox) ID() string { return s.id }

// Exec runs a command in the sandbox pod. Besides the request's environment
// the command gets the spec's environment, the proxy settings with this
// sandbox's token and a KOJO_CRED_<NAME> placeholder per credential.
func (s *k8sSandbox) Exec(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	if len(req.Command) == 0 && req.Script == "" {
		return sandbox.ExecResult{}, errors.New("k8s: exec needs a command or a script")
	}
	if err := validEnv(req.Env); err != nil {
		return sandbox.ExecResult{}, err
	}
	s.mu.Lock()
	meta := s.meta
	s.mu.Unlock()

	env := map[string]string{}
	maps.Copy(env, meta.Env)
	maps.Copy(env, req.Env)
	if err := s.proxyEnv(ctx, env, meta.Token); err != nil {
		return sandbox.ExecResult{}, err
	}
	for _, name := range meta.Credentials {
		env[placeholderEnv(name)] = sandbox.Placeholder(name)
	}
	dir := meta.Workspace
	if req.Dir != "" {
		dir = s.absolute(req.Dir)
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = sandbox.DefaultExecTimeout
	}
	maxOutput := req.MaxOutput
	if maxOutput <= 0 {
		maxOutput = sandbox.DefaultMaxOutput
	}
	stdout, stderr := newCapture(maxOutput, req.Stdout), newCapture(maxOutput, req.Stderr)

	start := time.Now()
	code, timedOut, err := s.run(ctx, timeout, dir, env, req.Argv(), req.Stdin, stdout, stderr)
	return sandbox.ExecResult{
		ExitCode: code,
		Stdout:   stdout.String(),
		Stderr:   stderr.String(),
		TimedOut: timedOut,
		Duration: time.Since(start),
	}, err
}

// run executes argv in the pod, tagged so that a timeout or a cancelled ctx
// can kill it and everything it started. timeout zero means no limit besides
// ctx.
func (s *k8sSandbox) run(ctx context.Context, timeout time.Duration, dir string, env map[string]string, argv []string, stdin io.Reader, stdout, stderr io.Writer) (code int, timedOut bool, err error) {
	target, err := s.target(ctx)
	if err != nil {
		return -1, false, err
	}
	marker, err := randomHex("", 12)
	if err != nil {
		return -1, false, err
	}
	pairs := make([]string, 0, len(env)+1)
	for name, value := range env {
		pairs = append(pairs, name+"="+value)
	}
	slices.Sort(pairs)
	pairs = append(pairs, execMarker+"="+marker)

	// The stream gets its own context: closing it does not stop the process
	// in the pod, so on a timeout the process is killed first and the stream
	// is left to end by itself.
	streamCtx, closeStream := context.WithCancel(context.WithoutCancel(ctx))
	defer closeStream()
	done := make(chan struct{})
	go func() {
		defer close(done)
		code, err = s.d.exec.Exec(streamCtx, target, wrap(dir, pairs, argv), stdin, stdout, stderr)
	}()

	var deadline <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	select {
	case <-done:
	case <-deadline:
		timedOut = true
	case <-ctx.Done():
	}
	if timedOut || ctx.Err() != nil {
		s.kill(target, marker)
		select {
		case <-done:
		case <-time.After(s.d.killGrace):
			closeStream()
			<-done
		}
		if ctx.Err() != nil {
			return -1, false, ctx.Err()
		}
		return 124, true, nil
	}
	if errors.Is(err, sandbox.ErrNotFound) {
		// The pod is gone. Forget its name: if the claim is still there the
		// controller is bringing up a new one.
		s.mu.Lock()
		s.pod = ""
		s.mu.Unlock()
		if _, claimErr := s.d.claim(ctx, s.id); claimErr == nil {
			err = fmt.Errorf("k8s: the pod of sandbox %s is gone and has not been replaced yet", s.id)
		}
	}
	return code, false, err
}

// kill ends every process of one Exec. It runs on its own context: the one
// that started the command has just ended.
func (s *k8sSandbox) kill(target ExecTarget, marker string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code, err := s.d.exec.Exec(ctx, target, []string{"sh", "-c", killScript, "kojo-kill", marker}, nil, io.Discard, io.Discard)
	if err != nil || code != 0 {
		s.d.log.Warn("could not kill a timed out command", "sandbox", s.id, "exit", code, "error", err)
	}
}

// CopyIn extracts a tar stream into dst, through `tar` in the pod.
func (s *k8sSandbox) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	dst = s.absolute(dst)
	stderr := newCapture(captureLimit, nil)
	code, _, err := s.run(ctx, 0, "/", nil, []string{"sh", "-c", copyInScript, "kojo-copy", dst}, r, io.Discard, stderr)
	if err != nil {
		return fmt.Errorf("k8s: copy into %s: %w", dst, err)
	}
	if code != 0 {
		return fmt.Errorf("k8s: copy into %s: tar exited %d: %s", dst, code, lastLine(stderr.String()))
	}
	return nil
}

// CopyOut streams src as a tar archive, through `tar` in the pod. A failure
// after the stream started is reported by Read.
func (s *k8sSandbox) CopyOut(ctx context.Context, src string) (io.ReadCloser, error) {
	src = s.absolute(src)
	code, _, err := s.run(ctx, 0, "/", nil, []string{"test", "-e", src}, nil, io.Discard, io.Discard)
	if err != nil {
		return nil, fmt.Errorf("k8s: copy out of %s: %w", src, err)
	}
	if code != 0 {
		return nil, fmt.Errorf("k8s: copy out of %s: no such file or directory in sandbox %s", src, s.id)
	}

	ctx, cancel := context.WithCancel(ctx)
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		stderr := newCapture(captureLimit, nil)
		argv := []string{"tar", "-cf", "-", "-C", path.Dir(src), "--", path.Base(src)}
		code, _, err := s.run(ctx, 0, "/", nil, argv, nil, pw, stderr)
		switch {
		case err != nil:
			_ = pw.CloseWithError(fmt.Errorf("k8s: copy out of %s: %w", src, err))
		case code != 0:
			_ = pw.CloseWithError(fmt.Errorf("k8s: copy out of %s: tar exited %d: %s", src, code, lastLine(stderr.String())))
		default:
			_ = pw.Close()
		}
	}()
	return &copyStream{PipeReader: pr, cancel: cancel, done: done}, nil
}

// copyStream is the reader CopyOut returns. Close stops the tar in the pod
// when the caller did not read to the end.
type copyStream struct {
	*io.PipeReader
	cancel context.CancelFunc
	done   chan struct{}
}

// Close ends the stream and waits for the tar command to be gone.
func (c *copyStream) Close() error {
	err := c.PipeReader.Close()
	c.cancel()
	<-c.done
	return err
}

// ApplyPolicy resolves the policy's credentials and hands allowlist and
// credentials to the proxy under this sandbox's ID and token. Nothing about
// the pod changes: it keeps its token, and the next Exec carries the
// placeholders of the new credential set.
func (s *k8sSandbox) ApplyPolicy(ctx context.Context, p sandbox.Policy) error {
	s.mu.Lock()
	meta := s.meta
	s.mu.Unlock()

	creds, err := s.d.resolve(ctx, meta.SessionID, p.Credentials)
	if err != nil {
		return err
	}
	if err := s.d.proxy.Set(ctx, proxy.Policy{SandboxID: s.id, Token: meta.Token, EgressAllow: p.EgressAllow, Credentials: creds,
		Refresh: s.d.refresh(s.id, meta.SessionID, p.Credentials)}); err != nil {
		return fmt.Errorf("k8s: set proxy policy: %w", err)
	}

	names := make([]string, 0, len(p.Credentials))
	for _, ref := range p.Credentials {
		names = append(names, ref.Name)
	}
	if !slices.Equal(names, meta.Credentials) {
		// Stored on the claim so that Get, in any replica, hands out the
		// same placeholders.
		patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": map[string]any{annCredentials: strings.Join(names, ",")}}})
		if err != nil {
			return fmt.Errorf("k8s: encode patch: %w", err)
		}
		_, err = s.d.dyn.Resource(claimGVR).Namespace(s.d.namespace).Patch(ctx, s.id, types.MergePatchType, patch, metav1.PatchOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: %q", sandbox.ErrNotFound, s.id)
		}
		if err != nil {
			return fmt.Errorf("k8s: record credentials on SandboxClaim %s: %w", s.id, err)
		}
	}
	s.mu.Lock()
	s.meta.Credentials = names
	s.mu.Unlock()
	return nil
}

// Ready=False reasons of a claim. terminalReasons are the ones waiting does
// not fix. settlingReasons are reported for a moment when the claim is
// reconciled before the controller has seen the template and warm pool
// EnsureTemplate just wrote; they only count after settleGrace.
var (
	terminalReasons = []string{"InvalidMetadata", "VolumeClaimTemplatesError", "ClaimExpired", "InvalidConfiguration", "SandboxExpired"}
	settlingReasons = []string{"TemplateNotFound", "WarmPoolNotFound"}
)

// waitReady waits until the claim is bound to a ready Sandbox and a command
// runs in its pod. request says what the pod asks the scheduler for: a pod
// that no node has room for fails the wait after the driver's unschedulable
// timeout, with the scheduler's reason and request, instead of at the end of
// ctx.
func (s *k8sSandbox) waitReady(ctx context.Context, request string) error {
	last := "the claim has no status yet"
	start := time.Now()
	var unschedulableSince time.Time
	for {
		claim, err := s.d.dyn.Resource(claimGVR).Namespace(s.d.namespace).Get(ctx, s.id, metav1.GetOptions{})
		switch {
		case err != nil && ctx.Err() == nil:
			return fmt.Errorf("k8s: get SandboxClaim %s: %w", s.id, err)
		case err == nil:
			status, reason, message := readyCondition(claim)
			if status == "True" {
				if _, err := s.target(ctx); err == nil {
					code, _, err := s.run(ctx, 0, "/", nil, []string{"true"}, nil, io.Discard, io.Discard)
					if err == nil && code == 0 {
						return nil
					}
					last = fmt.Sprintf("the pod is ready but a command does not run yet (exit %d, %v)", code, err)
				} else {
					last = err.Error()
				}
				break
			}
			if reason != "" {
				last = reason + ": " + message
				settled := time.Since(start) > s.d.settleGrace
				if slices.Contains(terminalReasons, reason) || (settled && slices.Contains(settlingReasons, reason)) {
					return fmt.Errorf("k8s: sandbox %s cannot start: %s", s.id, last)
				}
			}
			why, unschedulable := s.unschedulable(ctx, claim)
			if !unschedulable {
				unschedulableSince = time.Time{}
				break
			}
			if unschedulableSince.IsZero() {
				unschedulableSince = time.Now()
			}
			last = "its pod cannot be scheduled: " + why
			if waited := time.Since(unschedulableSince); waited >= s.d.unschedulable {
				return fmt.Errorf("k8s: sandbox %s cannot be scheduled: no node took its pod in %s (%s). The scheduler says: %s "+
					"Lower the kit's resources, or set sandbox.max_resources to what a node has room for",
					s.id, waited.Round(time.Second), request, sentence(why))
			}
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("k8s: sandbox %s did not become ready: %s", s.id, last)
		case <-time.After(s.d.pollInterval):
		}
	}
}

// unschedulable returns the scheduler's message when the claim's pod exists
// and no node can take it: its PodScheduled condition is False with reason
// Unschedulable ("0/1 nodes are available: 1 Insufficient cpu."). A pod that
// is not there yet, or is scheduled, is not unschedulable.
func (s *k8sSandbox) unschedulable(ctx context.Context, claim *unstructured.Unstructured) (string, bool) {
	var pod *corev1.Pod
	if name, err := s.podName(ctx, claim); err == nil {
		if pod, err = s.d.kube.CoreV1().Pods(s.d.namespace).Get(ctx, name, metav1.GetOptions{}); err != nil {
			return "", false
		}
	} else if pod = s.annotatedPod(ctx); pod == nil {
		return "", false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonUnschedulable {
			if c.Message == "" {
				return "no node can take the pod", true
			}
			return c.Message, true
		}
	}
	return "", false
}

// annotatedPod finds the pod that carries this sandbox's ID in its
// kojo.dev/sandbox-id annotation, which the claim asks the controller to
// set. It is the way to a pod before the claim names its Sandbox. It returns
// nil when there is none.
func (s *k8sSandbox) annotatedPod(ctx context.Context) *corev1.Pod {
	s.mu.Lock()
	skill := s.meta.Skill
	s.mu.Unlock()
	list, err := s.d.kube.CoreV1().Pods(s.d.namespace).List(ctx, metav1.ListOptions{LabelSelector: LabelSandbox + "=true," + LabelSkill + "=" + labelValue(skill)})
	if err != nil {
		return nil
	}
	for i := range list.Items {
		if list.Items[i].Annotations[annPodSandboxID] == s.id {
			return &list.Items[i]
		}
	}
	return nil
}

// sentence ends s with a period.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

// readyCondition returns the claim's Ready condition.
func readyCondition(claim *unstructured.Unstructured) (status, reason, message string) {
	conditions, _, _ := unstructured.NestedSlice(claim.Object, "status", "conditions")
	for _, c := range conditions {
		cond, ok := c.(map[string]any)
		if !ok || cond["type"] != "Ready" {
			continue
		}
		status, _ = cond["status"].(string)
		reason, _ = cond["reason"].(string)
		message, _ = cond["message"].(string)
	}
	return status, reason, message
}

// target finds the sandbox container, in the pod podName finds.
func (s *k8sSandbox) target(ctx context.Context) (ExecTarget, error) {
	s.mu.Lock()
	pod := s.pod
	s.mu.Unlock()
	if pod == "" {
		claim, err := s.d.claim(ctx, s.id)
		if err != nil {
			return ExecTarget{}, err
		}
		if pod, err = s.podName(ctx, claim); err != nil {
			return ExecTarget{}, err
		}
		s.mu.Lock()
		s.pod = pod
		s.mu.Unlock()
	}
	return ExecTarget{Namespace: s.d.namespace, Pod: pod, Container: containerName}, nil
}

// podName finds the pod of a claim: the claim names its Sandbox, and the
// Sandbox's pod has the Sandbox's name (or, for a Sandbox adopted from a warm
// pool by an older controller, the name in its pod-name annotation).
func (s *k8sSandbox) podName(ctx context.Context, claim *unstructured.Unstructured) (string, error) {
	name, _, _ := unstructured.NestedString(claim.Object, "status", "sandbox", "name")
	if name == "" {
		return "", fmt.Errorf("k8s: sandbox %s is not bound to a pod yet", s.id)
	}
	sb, err := s.d.dyn.Resource(sandboxGVR).Namespace(s.d.namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s: get Sandbox %s/%s: %w", s.d.namespace, name, err)
	}
	if pod := sb.GetAnnotations()[annLegacyPodName]; pod != "" {
		return pod, nil
	}
	return sb.GetName(), nil
}

// proxyEnv adds the proxy settings to env: the proxy URL carries the sandbox
// ID as user and its token as password, which is how the proxy picks the
// policy. Both spellings are set because tools disagree on the case. The
// proxy is given by address when kōjō can resolve its name, so the sandbox
// needs no DNS (see proxyAddress).
func (s *k8sSandbox) proxyEnv(ctx context.Context, env map[string]string, token string) error {
	u, err := url.Parse(s.proxyURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("k8s: invalid proxy URL %q", s.proxyURL)
	}
	if addr := s.d.proxyAddr.resolve(ctx, s.d, u.Hostname()); addr != "" {
		if port := u.Port(); port != "" {
			u.Host = net.JoinHostPort(addr, port)
		} else if strings.Contains(addr, ":") {
			u.Host = "[" + addr + "]"
		} else {
			u.Host = addr
		}
	}
	u.User = url.UserPassword(s.id, token)
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"} {
		env[name] = u.String()
	}
	const local = "localhost,127.0.0.1,::1"
	env["NO_PROXY"], env["no_proxy"] = local, local
	// git otherwise sends its first request without the credentials to
	// learn the proxy's method (http.proxyAuthMethod anyauth), which the
	// proxy refuses and records as an unauthenticated refusal.
	env["GIT_HTTP_PROXY_AUTHMETHOD"] = "basic"
	return nil
}

// proxyAddressTTL is how long a resolved proxy address is used before the
// name is resolved again: a Service that is replaced gets a new address.
const proxyAddressTTL = 30 * time.Second

// proxyAddress resolves the host of the proxy URL for every sandbox of a
// driver. The sandbox egress policy has no reason to allow DNS when the
// sandbox knows the proxy's address, and DNS is a way out of a sandbox: the
// cluster's resolver forwards any name, so a lookup of
// <data>.<a domain someone owns> reaches that domain's name servers.
type proxyAddress struct {
	mu    sync.Mutex
	host  string
	addr  string
	until time.Time
}

// resolve returns an address of host, or "" when host is an address already
// or kōjō cannot resolve it (it runs outside the cluster): the sandbox then
// gets the name, and needs DNS.
func (p *proxyAddress) resolve(ctx context.Context, d *Driver, host string) string {
	if net.ParseIP(host) != nil {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := d.now()
	if p.host == host && now.Before(p.until) {
		return p.addr
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := d.lookupHost(ctx, host)
	addr := ""
	if err == nil && len(addrs) > 0 {
		addr = addrs[0]
	}
	if addr == "" && host == p.host && p.addr != "" {
		// A Service keeps its address while it exists, so a failed lookup
		// keeps the last one rather than hand sandboxes a name they cannot
		// resolve.
		d.log.Warn("cannot resolve the proxy's name again; sandboxes keep its last address", "host", host, "address", p.addr, "error", err)
		p.until = now.Add(proxyAddressTTL)
		return p.addr
	}
	if addr != p.addr || host != p.host {
		if addr == "" {
			d.log.Warn("cannot resolve the proxy's name; sandboxes get the name and need DNS to reach it", "host", host, "error", err)
		} else {
			d.log.Info("sandboxes reach the proxy by address", "host", host, "address", addr)
		}
	}
	p.host, p.addr, p.until = host, addr, now.Add(proxyAddressTTL)
	return addr
}

// absolute resolves p against the workspace when it is relative.
func (s *k8sSandbox) absolute(p string) string {
	if !path.IsAbs(p) {
		s.mu.Lock()
		p = path.Join(s.meta.Workspace, p)
		s.mu.Unlock()
	}
	return path.Clean(p)
}

// placeholderEnv is the variable that carries a credential's placeholder:
// KOJO_CRED_GITHUB for "github".
func placeholderEnv(name string) string {
	var b strings.Builder
	b.WriteString("KOJO_CRED_")
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

// lastLine returns the last non-empty line of s.
func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}
