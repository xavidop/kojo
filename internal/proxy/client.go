package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xavidop/kojo/internal/sandbox"
)

// DefaultCheckInterval is how often a Client asks each proxy replica for its
// status: whether it restarted, and whether it holds what it should.
const DefaultCheckInterval = 2 * time.Second

// DefaultResolveInterval is how often a Client that discovers replicas
// through DNS resolves their name again.
const DefaultResolveInterval = 5 * time.Second

const (
	// resendTimeout bounds re-sending one policy, Refresh included.
	resendTimeout = 30 * time.Second
	// resendParallel is how many policies a Client sends again at once.
	resendParallel = 8
	// maxSeenInstances bounds the instances a Client remembers per replica
	// address, to notice an address that answers for several replicas.
	maxSeenInstances = 16
	// statusTimeout bounds one status check, so that a replica that does
	// not answer holds up the others' catch-up for no longer.
	statusTimeout = 5 * time.Second
)

// ClientOptions configure a Client.
type ClientOptions struct {
	// URL is the base of the remote proxy's admin API: http://kojo-proxy:3129.
	// Without DiscoverDNS it is one replica.
	URL string
	// URLs are the admin APIs of several replicas, instead of URL.
	URLs []string
	// DiscoverDNS treats every address the host of URL resolves to as one
	// replica, with URL's scheme, port and path, and resolves it again every
	// ResolveInterval: a Kubernetes headless Service that publishes replicas
	// before they are ready.
	DiscoverDNS bool
	// ResolveInterval is how often Run resolves the replicas again. Default
	// DefaultResolveInterval.
	ResolveInterval time.Duration
	// LookupHost resolves a host name for DiscoverDNS. Default:
	// net.DefaultResolver.LookupHost.
	LookupHost func(ctx context.Context, host string) ([]string, error)
	// Token is the remote proxy's admin token.
	Token string
	// HTTPClient makes the requests. Default: a client with a 15s timeout
	// that ignores the environment's proxy settings and, with DiscoverDNS on
	// https, checks each replica's certificate against the host of URL.
	HTTPClient *http.Client
	// CheckInterval is how often Run asks each replica for its status.
	// Default DefaultCheckInterval.
	CheckInterval time.Duration
	// Logger receives restarts of replicas, replicas found and gone, and
	// policies that could not be sent. Credential values are never logged.
	// Default: discard.
	Logger *slog.Logger
	// Registerer receives kojo_proxy_policies_resent_total{replica}. Nil
	// means no metrics.
	Registerer prometheus.Registerer
}

// Client drives a remote kojo-proxy through its admin API, one replica or
// several. It implements Controller, so a driver does not care whether the
// proxy is embedded or remote.
//
// Each replica keeps policies in memory and loses them when it restarts.
// The Client sends every Set and Delete to every replica it knows, and
// remembers the last policy it set for each sandbox, in memory, until it
// deletes that sandbox. Run keeps the replicas in line with it: a replica
// that restarted, that appeared, or that missed a Set gets the policies it
// lacks (credentials resolved again through Policy.Refresh, or the ones the
// Client has that have not expired), one that missed a Delete gets it again,
// and once a replica holds everything the Client tells it so, which is what
// makes a new replica ready.
//
// The admin API carries real credentials in policies. Run it on a network
// only the core can reach, or behind TLS.
type Client struct {
	token        string
	hc           *http.Client
	log          *slog.Logger
	every        time.Duration
	resolveEvery time.Duration
	// dns is the URL whose host names every replica; nil for a fixed list.
	dns    *url.URL
	lookup func(ctx context.Context, host string) ([]string, error)
	resent *prometheus.CounterVec
	// wake makes Run check at once: an answer carried a new instance, a
	// replica appeared, or a call missed one.
	wake chan struct{}
	// resolving serializes resolutions.
	resolving sync.Mutex

	mu sync.Mutex
	// replicas are the known replicas by base URL.
	replicas map[string]*replica
	// resolved reports whether a DNS resolution has succeeded.
	resolved bool
	policies map[string]*remembered
	locks    map[string]*idLock
}

// replica is one proxy replica as the Client knows it. Its fields are
// guarded by Client.mu.
type replica struct {
	// base is the admin API's base URL; addr is its host:port, the name of
	// the replica in logs and metrics.
	base, addr string
	// instance is the replica's instance as the last answer from it named,
	// "" before any.
	instance string
	// seen are instances this address has named. An address that switches
	// back to one of them answers for several replicas (a load balancer).
	seen   map[string]bool
	shared bool
	// synced is the instance the Client told that it holds everything.
	synced string
	// deletes are sandboxes whose delete has not reached the current
	// instance.
	deletes map[string]bool
	// down is the error of the last call that could not reach the replica,
	// nil once it answers.
	down error
}

// remembered is the last policy a Client set for one sandbox. A Set
// replaces it with a new one, so a re-send that finds another pointer knows
// it was overtaken.
type remembered struct {
	policy Policy
	// values is the context Set was called with, without its cancellation.
	// Refresh resolves with the same values: the reference repository the
	// core is cloning, for one.
	values context.Context
	// setAt is when Set sent the policy. Every send carries it, so a replica
	// can tell which of two policies for a sandbox is newer.
	setAt time.Time
	// held are the replica instances known to hold the policy.
	held map[string]bool
}

// idLock orders the calls about one sandbox: a re-send never overtakes a
// Set or a Delete of the same sandbox.
type idLock struct {
	mu   sync.Mutex
	refs int
}

var _ Controller = (*Client)(nil)

// NewClient returns a Client for the admin APIs o names.
func NewClient(o ClientOptions) (*Client, error) {
	if o.Token == "" {
		return nil, ErrNoAdminToken
	}
	var bases []*url.URL
	switch {
	case o.URL != "" && len(o.URLs) > 0:
		return nil, errors.New("proxy: set the admin URL or a list of admin URLs, not both")
	case o.URL != "":
		u, err := parseAdminURL(o.URL)
		if err != nil {
			return nil, err
		}
		bases = []*url.URL{u}
	case len(o.URLs) > 0:
		if o.DiscoverDNS {
			return nil, errors.New("proxy: DNS discovery resolves one admin URL, not a list")
		}
		for _, raw := range o.URLs {
			u, err := parseAdminURL(raw)
			if err != nil {
				return nil, err
			}
			bases = append(bases, u)
		}
	default:
		return nil, errors.New("proxy: no admin URL")
	}
	hc := o.HTTPClient
	if hc == nil {
		tr := &http.Transport{Proxy: nil}
		if o.DiscoverDNS && bases[0].Scheme == "https" {
			// Requests go to each replica's address; its certificate is
			// for the name.
			tr.TLSClientConfig = &tls.Config{ServerName: bases[0].Hostname(), MinVersion: tls.VersionTLS12}
		}
		hc = &http.Client{Timeout: 15 * time.Second, Transport: tr}
	}
	if o.CheckInterval <= 0 {
		o.CheckInterval = DefaultCheckInterval
	}
	if o.ResolveInterval <= 0 {
		o.ResolveInterval = DefaultResolveInterval
	}
	if o.LookupHost == nil {
		o.LookupHost = net.DefaultResolver.LookupHost
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	c := &Client{token: o.Token, hc: hc, log: o.Logger, every: o.CheckInterval, resolveEvery: o.ResolveInterval,
		lookup: o.LookupHost, wake: make(chan struct{}, 1),
		replicas: map[string]*replica{}, policies: map[string]*remembered{}, locks: map[string]*idLock{}}
	if o.DiscoverDNS {
		c.dns = bases[0]
	} else {
		for _, u := range bases {
			r := newReplica(u)
			c.replicas[r.base] = r
		}
	}
	if o.Registerer != nil {
		counter := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kojo_proxy_policies_resent_total",
			Help: "Sandbox policies sent to a kojo-proxy replica again because it had restarted, was new, or had missed them, by replica.",
		}, []string{"replica"})
		if err := o.Registerer.Register(counter); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return nil, fmt.Errorf("proxy: register metrics: %w", err)
			}
			existing, ok := already.ExistingCollector.(*prometheus.CounterVec)
			if !ok {
				return nil, fmt.Errorf("proxy: register metrics: %w", err)
			}
			counter = existing
		}
		c.resent = counter
	}
	return c, nil
}

func parseAdminURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil {
		return nil, fmt.Errorf("proxy: admin URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("proxy: admin URL %q must be an http or https URL", raw)
	}
	return u, nil
}

func newReplica(u *url.URL) *replica {
	return &replica{base: u.String(), addr: u.Host, seen: map[string]bool{}, deletes: map[string]bool{}}
}

// answer is what one replica answered to a call.
type answer struct {
	rep      *replica
	instance string
	err      error
}

// each makes call on every replica at once, with its index in reps, and
// returns their answers in the order of reps.
func each(reps []*replica, call func(i int, rep *replica) (string, error)) []answer {
	out := make([]answer, len(reps))
	var wg sync.WaitGroup
	for i, rep := range reps {
		wg.Go(func() {
			instance, err := call(i, rep)
			out[i] = answer{rep: rep, instance: instance, err: err}
		})
	}
	wg.Wait()
	return out
}

// refused reports whether err is a replica refusing a request (4xx), as
// opposed to not being reachable.
func refused(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.code >= 400 && se.code < 500
}

// Set creates or replaces the policy of p.SandboxID on every replica and
// remembers it.
//
// It calls the replicas that answered at their last contact (all of them
// when none did) and succeeds when at least one took the policy and none
// refused it. A replica that could not be reached is behind: Run sends it
// the policy as soon as it answers, and until then it holds what it had.
// Failing the call instead would not undo the policy on the replicas that
// took it, and would make one replica that is down, or rolling, fail every
// sandbox.
func (c *Client) Set(ctx context.Context, p Policy) error {
	if p.SandboxID == "" {
		return errors.New("proxy: policy needs a sandbox ID")
	}
	body, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("proxy: encode policy: %w", err)
	}
	reps, err := c.reachable(ctx)
	if err != nil {
		return err
	}
	unlock := c.lock(p.SandboxID)
	defer unlock()
	setAt := time.Now()
	path := "/v1/policies/" + url.PathEscape(p.SandboxID) + "?set_at=" + url.QueryEscape(setAt.UTC().Format(time.RFC3339Nano))
	answers := each(reps, func(_ int, rep *replica) (string, error) {
		return c.putPolicy(ctx, rep, path, p, body)
	})
	held := map[string]bool{}
	var took []*replica
	var refusals, failures []error
	for _, a := range answers {
		switch {
		case a.err == nil:
			took = append(took, a.rep)
			if a.instance != "" {
				held[a.instance] = true
			}
		case refused(a.err):
			refusals = append(refusals, a.err)
		default:
			failures = append(failures, a.err)
		}
	}
	if len(took) == 0 {
		return errors.Join(append(refusals, failures...)...)
	}
	c.mu.Lock()
	c.policies[p.SandboxID] = &remembered{policy: p, values: context.WithoutCancel(ctx), setAt: setAt, held: held}
	for _, rep := range took {
		delete(rep.deletes, p.SandboxID)
	}
	behind := len(c.replicas) - len(took)
	c.mu.Unlock()
	if behind > 0 {
		c.log.Warn("a kojo-proxy replica does not have a sandbox's policy yet: sending it when it answers",
			"sandbox", p.SandboxID, "replicas", behind, "error", errors.Join(append(refusals, failures...)...))
		c.poke()
	}
	return errors.Join(refusals...)
}

// Delete forgets a sandbox, here and on every replica. A replica the delete
// does not reach gets it again from Run until it lands, or until the
// replica restarts (and so holds nothing) or is gone. Delete returns an
// error when no replica took it or one refused it.
func (c *Client) Delete(ctx context.Context, sandboxID string) error {
	if sandboxID == "" {
		return nil
	}
	unlock := c.lock(sandboxID)
	defer unlock()
	c.mu.Lock()
	delete(c.policies, sandboxID)
	c.mu.Unlock()
	reps, err := c.reachable(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	all := c.sortedReplicas()
	for _, rep := range all {
		// Every replica owes the delete until it answers it.
		rep.deletes[sandboxID] = true
	}
	c.mu.Unlock()
	path := "/v1/policies/" + url.PathEscape(sandboxID)
	answers := each(reps, func(_ int, rep *replica) (string, error) {
		return c.do(ctx, rep, http.MethodDelete, path, nil, nil)
	})
	var refusals, failures []error
	done := 0
	c.mu.Lock()
	for _, a := range answers {
		switch {
		case a.err == nil:
			delete(a.rep.deletes, sandboxID)
			done++
		case refused(a.err):
			refusals = append(refusals, a.err)
		default:
			failures = append(failures, a.err)
		}
	}
	behind := len(all) - done
	c.mu.Unlock()
	if behind > 0 {
		c.log.Warn("a kojo-proxy replica still holds a deleted sandbox's policy: deleting it when it answers",
			"sandbox", sandboxID, "replicas", behind, "error", errors.Join(append(refusals, failures...)...))
		c.poke()
	}
	if done == 0 {
		return errors.Join(append(refusals, failures...)...)
	}
	return errors.Join(refusals...)
}

// Endpoint returns the address and CA the replicas advertise. Replicas that
// advertise different ones are an error: a sandbox trusts one CA, and its
// requests land on any replica.
func (c *Client) Endpoint(ctx context.Context) (Endpoint, error) {
	reps, err := c.reachable(ctx)
	if err != nil {
		return Endpoint{}, err
	}
	eps := make([]Endpoint, len(reps))
	answers := each(reps, func(i int, rep *replica) (string, error) {
		return c.do(ctx, rep, http.MethodGet, "/v1/endpoint", nil, &eps[i])
	})
	var errs []error
	first := -1
	for i, a := range answers {
		if a.err != nil {
			errs = append(errs, a.err)
			continue
		}
		if first < 0 {
			first = i
			continue
		}
		if !bytes.Equal(eps[i].CACertPEM, eps[first].CACertPEM) {
			return Endpoint{}, fmt.Errorf("proxy: kojo-proxy replicas %s and %s use different CAs: give every replica the same ca_cert_file and ca_key_file",
				reps[first].addr, reps[i].addr)
		}
		if eps[i].URL != eps[first].URL {
			return Endpoint{}, fmt.Errorf("proxy: kojo-proxy replicas %s and %s advertise different addresses (%s, %s): give them the same advertise_url",
				reps[first].addr, reps[i].addr, eps[first].URL, eps[i].URL)
		}
	}
	if first < 0 {
		return Endpoint{}, errors.Join(errs...)
	}
	return eps[first], nil
}

// ReplicaStatus is one kojo-proxy replica as a Client sees it.
type ReplicaStatus struct {
	// Address is the replica's admin address, host:port.
	Address string
	// Err is set when the replica did not answer; the other fields but
	// PendingDeletes are then empty.
	Err error
	// Instance is the replica's instance.
	Instance string
	// Ready is the replica's own readiness: whether it takes sandbox
	// traffic.
	Ready bool
	// Synced reports whether a kōjō server told this instance that it holds
	// everything that server remembers.
	Synced bool
	// Policies is how many sandbox policies the replica holds, from every
	// kōjō server.
	Policies int
	// Missing is how many of the policies this Client remembers the
	// replica's instance is not known to hold.
	Missing int
	// PendingDeletes is how many deletes have not reached the replica yet.
	PendingDeletes int
	// CA is the SHA-256 of the CA certificate the replica advertises, in hex.
	CA string
	// Shared reports that the address has answered for more than one
	// replica: it is a load balancer, and the replicas behind it are not
	// each kept in line.
	Shared bool
}

// ReplicaReport is what Report found.
type ReplicaReport struct {
	// Remembered is how many sandbox policies this Client remembers.
	Remembered int
	// Replicas are the known replicas, by address.
	Replicas []ReplicaStatus
}

// Report asks every known replica, after resolving them again, for its
// status and CA. kojo doctor reads it.
func (c *Client) Report(ctx context.Context) (ReplicaReport, error) {
	if c.dns != nil {
		if err := c.resolve(ctx); err != nil {
			return ReplicaReport{}, err
		}
	}
	c.mu.Lock()
	reps := c.sortedReplicas()
	remembered := len(c.policies)
	c.mu.Unlock()
	if len(reps) == 0 {
		return ReplicaReport{}, errors.New("proxy: no kojo-proxy replica is known")
	}
	out := ReplicaReport{Remembered: remembered, Replicas: make([]ReplicaStatus, len(reps))}
	var wg sync.WaitGroup
	for i, rep := range reps {
		wg.Go(func() {
			st := ReplicaStatus{Address: rep.addr}
			var s Status
			var ep Endpoint
			_, err := c.do(ctx, rep, http.MethodGet, "/v1/status", nil, &s)
			if err == nil {
				_, err = c.do(ctx, rep, http.MethodGet, "/v1/endpoint", nil, &ep)
			}
			c.mu.Lock()
			st.PendingDeletes = len(rep.deletes)
			st.Shared = rep.shared
			if err == nil {
				st.Instance, st.Ready, st.Synced, st.Policies = s.Instance, s.Ready, s.Synced, s.Policies
				for _, r := range c.policies {
					if !r.held[s.Instance] {
						st.Missing++
					}
				}
			}
			c.mu.Unlock()
			if err != nil {
				st.Err = err
			} else {
				sum := sha256.Sum256(ep.CACertPEM)
				st.CA = hex.EncodeToString(sum[:])
			}
			out.Replicas[i] = st
		})
	}
	wg.Wait()
	return out, nil
}

// Run keeps the replicas in line with what the Client remembers, until ctx
// ends. Every CheckInterval, and at once when an answer names an instance
// it has not seen or a call missed a replica, it asks each replica for its
// status, sends it the deletes and policies it lacks, and then tells it it
// is synced. With DNS discovery it resolves the replicas every
// ResolveInterval. It returns nil when ctx ends.
func (c *Client) Run(ctx context.Context) error {
	var resolve <-chan time.Time
	if c.dns != nil {
		c.resolveOrLog(ctx)
		t := time.NewTicker(c.resolveEvery)
		defer t.Stop()
		resolve = t.C
	}
	t := time.NewTicker(c.every)
	defer t.Stop()
	for {
		c.sync(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-c.wake:
		case <-resolve:
			c.resolveOrLog(ctx)
		}
	}
}

func (c *Client) resolveOrLog(ctx context.Context) {
	if err := c.resolve(ctx); err != nil && ctx.Err() == nil {
		c.log.Warn("could not resolve the kojo-proxy replicas: keeping the ones known", "error", err)
	}
}

// resolve looks the replicas up again: an address that appears is a new
// replica, one that is gone is forgotten with what it still owed. A failed
// lookup changes nothing.
func (c *Client) resolve(ctx context.Context) error {
	c.resolving.Lock()
	defer c.resolving.Unlock()
	host := c.dns.Hostname()
	addrs, err := c.lookup(ctx, host)
	if err == nil && len(addrs) == 0 {
		err = errors.New("no address")
	}
	if err != nil {
		return fmt.Errorf("proxy: resolve the kojo-proxy replicas at %s: %w", host, err)
	}
	port := c.dns.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[c.dns.Scheme]
	}
	want := map[string]*url.URL{}
	for _, a := range addrs {
		u := *c.dns
		u.Host = net.JoinHostPort(a, port)
		want[u.String()] = &u
	}
	var found []*replica
	gone := map[string]int{} // address -> deletes it still owed
	c.mu.Lock()
	for base, u := range want {
		if c.replicas[base] == nil {
			r := newReplica(u)
			c.replicas[base] = r
			found = append(found, r)
		}
	}
	for base, r := range c.replicas {
		if want[base] == nil {
			delete(c.replicas, base)
			gone[r.addr] = len(r.deletes)
		}
	}
	first := !c.resolved
	c.resolved = true
	c.mu.Unlock()
	for _, r := range found {
		if !first {
			c.log.Info("found a kojo-proxy replica", "replica", r.addr)
		}
	}
	for addr, owed := range gone {
		c.log.Info("a kojo-proxy replica is gone: forgetting it", "replica", addr, "pending_deletes", owed)
		if c.resent != nil {
			c.resent.DeleteLabelValues(addr)
		}
	}
	if len(found) > 0 {
		c.poke()
	}
	return nil
}

// reachable returns the replicas that answered at their last contact, or
// all known ones when none did. With DNS discovery it resolves them first
// if that has never worked.
func (c *Client) reachable(ctx context.Context) ([]*replica, error) {
	if c.dns != nil {
		c.mu.Lock()
		resolved := c.resolved
		c.mu.Unlock()
		if !resolved {
			if err := c.resolve(ctx); err != nil {
				return nil, err
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	all := c.sortedReplicas()
	if len(all) == 0 {
		return nil, errors.New("proxy: no kojo-proxy replica is known")
	}
	var up []*replica
	for _, r := range all {
		if r.down == nil {
			up = append(up, r)
		}
	}
	if len(up) == 0 {
		return all, nil
	}
	return up, nil
}

// sortedReplicas returns the known replicas by base URL. c.mu is held.
func (c *Client) sortedReplicas() []*replica {
	out := make([]*replica, 0, len(c.replicas))
	for _, r := range c.replicas {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *replica) int { return strings.Compare(a.base, b.base) })
	return out
}

// live is a replica that answered a status check, with the instance it
// named.
type live struct {
	rep      *replica
	instance string
}

// sync brings every replica that answers in line with the Client: deletes
// it missed, policies it lacks, and then the synced mark.
func (c *Client) sync(ctx context.Context) {
	c.mu.Lock()
	reps := c.sortedReplicas()
	c.mu.Unlock()
	statuses := make([]Status, len(reps))
	answers := each(reps, func(i int, rep *replica) (string, error) {
		sctx, cancel := context.WithTimeout(ctx, statusTimeout)
		defer cancel()
		instance, err := c.do(sctx, rep, http.MethodGet, "/v1/status", nil, &statuses[i])
		var se *statusError
		if errors.As(err, &se) && se.code == http.StatusNotFound {
			// A proxy from before replicas, during an upgrade: it still
			// names its instance.
			var body instanceBody
			instance, err = c.do(sctx, rep, http.MethodGet, "/v1/instance", nil, &body)
			statuses[i] = Status{Instance: body.Instance}
		}
		return instance, err
	})
	var up []live
	for i, a := range answers {
		if a.err != nil {
			if ctx.Err() == nil {
				c.log.Debug("kojo-proxy replica status check failed", "replica", a.rep.addr, "error", a.err)
			}
			continue
		}
		up = append(up, live{rep: a.rep, instance: statuses[i].Instance})
	}
	c.pruneHeld()
	if len(up) == 0 {
		return
	}

	// Deletes first: a sandbox deleted and set again gets the new policy
	// after the old one is gone.
	var wg sync.WaitGroup
	for _, l := range up {
		wg.Go(func() { c.flushDeletes(ctx, l) })
	}
	wg.Wait()

	// Then the policies each replica's instance is not known to hold.
	targets := map[string][]live{}
	c.mu.Lock()
	for id, r := range c.policies {
		for _, l := range up {
			if !r.held[l.instance] {
				targets[id] = append(targets[id], l)
			}
		}
	}
	c.mu.Unlock()
	if len(targets) > 0 {
		sem := make(chan struct{}, resendParallel)
		for id, to := range targets {
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				c.resend(ctx, id, to)
			})
		}
		wg.Wait()
	}

	// A replica that now holds everything is told so; that is what makes
	// a new replica ready.
	for _, l := range up {
		if !c.complete(l) {
			continue
		}
		wg.Go(func() {
			body, _ := json.Marshal(instanceBody{Instance: l.instance})
			if _, err := c.do(ctx, l.rep, http.MethodPost, "/v1/synced", body, nil); err != nil {
				if ctx.Err() == nil {
					c.log.Debug("could not tell a kojo-proxy replica it is synced", "replica", l.rep.addr, "error", err)
				}
				return
			}
			c.mu.Lock()
			if l.rep.instance == l.instance {
				l.rep.synced = l.instance
			}
			c.mu.Unlock()
		})
	}
	wg.Wait()
}

// complete reports whether l's instance holds every policy the Client
// remembers, owes no delete, and has not been told so yet.
func (c *Client) complete(l live) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if l.rep.instance != l.instance || l.rep.synced == l.instance || len(l.rep.deletes) > 0 {
		return false
	}
	for _, r := range c.policies {
		if !r.held[l.instance] {
			return false
		}
	}
	return true
}

// pruneHeld forgets, in every remembered policy, the instances no known
// replica names any more.
func (c *Client) pruneHeld() {
	c.mu.Lock()
	defer c.mu.Unlock()
	current := map[string]bool{}
	for _, r := range c.replicas {
		if r.instance != "" {
			current[r.instance] = true
		}
	}
	for _, r := range c.policies {
		for inst := range r.held {
			if !current[inst] {
				delete(r.held, inst)
			}
		}
	}
}

// flushDeletes sends l the deletes it missed.
func (c *Client) flushDeletes(ctx context.Context, l live) {
	c.mu.Lock()
	ids := make([]string, 0, len(l.rep.deletes))
	for id := range l.rep.deletes {
		ids = append(ids, id)
	}
	c.mu.Unlock()
	slices.Sort(ids)
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		c.flushDelete(ctx, l.rep, id)
	}
}

func (c *Client) flushDelete(ctx context.Context, rep *replica, id string) {
	unlock := c.lock(id)
	defer unlock()
	c.mu.Lock()
	pending := rep.deletes[id]
	c.mu.Unlock()
	if !pending {
		return
	}
	if _, err := c.do(ctx, rep, http.MethodDelete, "/v1/policies/"+url.PathEscape(id), nil, nil); err != nil {
		if ctx.Err() == nil {
			c.log.Warn("could not delete a sandbox's policy on a kojo-proxy replica that missed it", "replica", rep.addr, "sandbox", id, "error", err)
		}
		return
	}
	c.mu.Lock()
	delete(rep.deletes, id)
	c.mu.Unlock()
	c.log.Info("deleted a sandbox's policy on a kojo-proxy replica that had missed it", "replica", rep.addr, "sandbox", id)
}

// resend sends one remembered policy again as a restore, to the replicas
// in to, which the status check found without it. Its credentials are
// resolved once for all of them. A sandbox that is gone, or whose policy is
// newer on a replica (another kōjō replica set it), is forgotten. A failure
// is retried at the next check.
func (c *Client) resend(ctx context.Context, id string, to []live) {
	c.mu.Lock()
	r := c.policies[id]
	var p Policy
	var values context.Context
	var setAt time.Time
	if r != nil {
		p, values, setAt = r.policy, r.values, r.setAt
	}
	c.mu.Unlock()
	if r == nil {
		return
	}

	rctx, cancel := context.WithTimeout(values, resendTimeout)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	creds, err := c.credentials(rctx, p)
	if ctx.Err() != nil {
		return // shutting down: nothing was sent
	}
	if errors.Is(err, sandbox.ErrNotFound) {
		c.forget(id, r)
		c.log.Info("not sending kojo-proxy the policy of a sandbox that is gone", "sandbox", id)
		return
	}
	p.Credentials = creds

	unlock := c.lock(id)
	defer unlock()
	c.mu.Lock()
	current := c.policies[id] == r
	c.mu.Unlock()
	if !current {
		return // set again or deleted while its credentials were resolved
	}
	sent := false
	for _, l := range to {
		applied, instance, err := c.restore(rctx, l.rep, p, setAt)
		if err != nil {
			if ctx.Err() == nil {
				c.log.Warn("could not send a kojo-proxy replica a sandbox's policy again", "replica", l.rep.addr, "sandbox", id, "error", err)
			}
			continue
		}
		if !applied {
			c.forget(id, r)
			c.log.Info("kojo-proxy holds a newer policy for the sandbox, set by another kōjō replica: forgetting this one",
				"replica", l.rep.addr, "sandbox", id)
			return
		}
		if instance == "" {
			instance = l.instance
		}
		c.mu.Lock()
		r.held[instance] = true
		c.mu.Unlock()
		sent = true
		if c.resent != nil {
			c.resent.WithLabelValues(l.rep.addr).Inc()
		}
		c.log.Info("sent a kojo-proxy replica a sandbox's policy again", "replica", l.rep.addr, "sandbox", id, "instance", instance)
	}
	if sent {
		c.mu.Lock()
		r.policy.Credentials = creds
		c.mu.Unlock()
	}
}

// credentials are the ones a re-sent policy carries: resolved again when the
// policy has a Refresh, otherwise (or when Refresh fails) the ones it has.
// Either way, a value that has expired is left out.
func (c *Client) credentials(ctx context.Context, p Policy) ([]sandbox.HostCredential, error) {
	have := p.Credentials
	if p.Refresh != nil {
		fresh, err := p.Refresh(ctx)
		switch {
		case err == nil:
			have = fresh
		case errors.Is(err, sandbox.ErrNotFound):
			return nil, err
		case ctx.Err() == nil:
			c.log.Warn("could not resolve a sandbox's credentials again: sending the ones that have not expired",
				"sandbox", p.SandboxID, "error", err)
		}
	}
	return unexpired(have, time.Now()), nil
}

// unexpired returns the credentials that have no expiry or expire after now.
func unexpired(creds []sandbox.HostCredential, now time.Time) []sandbox.HostCredential {
	var out []sandbox.HostCredential
	for _, cr := range creds {
		if cr.Expires.IsZero() || now.Before(cr.Expires) {
			out = append(out, cr)
		}
	}
	return out
}

// restore sends p to rep as a restore of the policy set at setAt. It
// reports whether the replica applied it and which instance answered.
func (c *Client) restore(ctx context.Context, rep *replica, p Policy, setAt time.Time) (bool, string, error) {
	body, err := json.Marshal(p)
	if err != nil {
		return false, "", fmt.Errorf("proxy: encode policy: %w", err)
	}
	path := "/v1/policies/" + url.PathEscape(p.SandboxID) + "?restore=" + url.QueryEscape(setAt.UTC().Format(time.RFC3339Nano))
	instance, err := c.putPolicy(ctx, rep, path, p, body)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusConflict {
		return false, instance, nil
	}
	if err != nil {
		return false, "", err
	}
	return true, instance, nil
}

// putPolicy sends a policy's body to rep. A proxy from before
// HostCredential.GitFetch refuses that field (its admin API refuses unknown
// fields), so the policy goes to it once more without the field, and that
// proxy applies its own read-only rule until it is upgraded.
func (c *Client) putPolicy(ctx context.Context, rep *replica, path string, p Policy, body []byte) (string, error) {
	instance, err := c.do(ctx, rep, http.MethodPut, path, body, nil)
	var se *statusError
	if !errors.As(err, &se) || se.code != http.StatusBadRequest || !strings.Contains(se.msg, `unknown field "git_fetch"`) {
		return instance, err
	}
	c.log.Warn("a kojo-proxy replica refuses git_fetch: it gets the policy without it and enforces its older read-only rule until it is upgraded",
		"replica", rep.addr, "sandbox", p.SandboxID)
	creds := slices.Clone(p.Credentials)
	for i := range creds {
		creds[i].GitFetch = false
	}
	p.Credentials = creds
	older, merr := json.Marshal(p)
	if merr != nil {
		return instance, err
	}
	return c.do(ctx, rep, http.MethodPut, path, older, nil)
}

// forget drops the remembered policy of id if it is still r.
func (c *Client) forget(id string, r *remembered) {
	c.mu.Lock()
	if c.policies[id] == r {
		delete(c.policies, id)
	}
	c.mu.Unlock()
}

// remembers reports whether the Client remembers a policy for id.
func (c *Client) remembers(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.policies[id] != nil
}

// lock takes the lock of one sandbox and returns its release.
func (c *Client) lock(id string) (unlock func()) {
	c.mu.Lock()
	l := c.locks[id]
	if l == nil {
		l = &idLock{}
		c.locks[id] = l
	}
	l.refs++
	c.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		c.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(c.locks, id)
		}
		c.mu.Unlock()
	}
}

// poke makes Run check at once.
func (c *Client) poke() {
	select {
	case c.wake <- struct{}{}:
	default:
	}
}

// observe records the instance an answer from rep named. A new one means
// the replica restarted: it holds no policy and owes no delete, and Run is
// woken to send it what it lacks. An address that names an instance it
// named before, after another, answers for several replicas.
func (c *Client) observe(rep *replica, instance string) {
	if instance == "" {
		return
	}
	c.mu.Lock()
	previous := rep.instance
	if instance == previous {
		c.mu.Unlock()
		return
	}
	back := rep.seen[instance]
	newlyShared := back && !rep.shared
	if back {
		rep.shared = true
	} else {
		if len(rep.seen) >= maxSeenInstances {
			clear(rep.seen)
		}
		rep.seen[instance] = true
		if previous != "" {
			clear(rep.deletes)
		}
	}
	rep.instance = instance
	rep.synced = ""
	c.mu.Unlock()
	switch {
	case newlyShared:
		c.log.Error("the kojo-proxy admin address answers for more than one replica: point kōjō at every replica (sandbox.proxy.admin_discovery: dns with a headless Service, or admin_urls)",
			"replica", rep.addr)
	case !back && previous != "":
		c.log.Info("kojo-proxy restarted", "replica", rep.addr, "previous", previous, "instance", instance)
	}
	c.poke()
}

// reached records whether a call reached rep, and logs the change.
func (c *Client) reached(rep *replica, err error) {
	c.mu.Lock()
	was := rep.down
	rep.down = err
	c.mu.Unlock()
	switch {
	case was == nil && err != nil:
		c.log.Warn("a kojo-proxy replica does not answer: kōjō sends it what it missed when it does", "replica", rep.addr, "error", err)
	case was != nil && err == nil:
		c.log.Info("a kojo-proxy replica answers again", "replica", rep.addr)
	}
}

// statusError is an admin API answer outside 2xx.
type statusError struct {
	method, path, addr, status string
	code                       int
	msg                        string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("proxy: admin %s %s at %s: %s: %s", e.method, e.path, e.addr, e.status, e.msg)
}

// do calls rep's admin API and returns the instance the answer names, ""
// when there was no answer or it names none.
func (c *Client) do(ctx context.Context, rep *replica, method, path string, body []byte, out any) (string, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rep.base+path, rd)
	if err != nil {
		return "", fmt.Errorf("proxy: admin request: %w", err)
	}
	// The path without the query: a restore's carries only a time, but
	// errors name the route, not the call.
	route, _, _ := strings.Cut(path, "?")
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		err = fmt.Errorf("proxy: admin %s %s at %s: %w", method, route, rep.addr, err)
		// A call given up (shutting down) says nothing about the replica;
		// one that ran out of time does.
		if !errors.Is(ctx.Err(), context.Canceled) {
			c.reached(rep, err)
		}
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	instance := resp.Header.Get(InstanceHeader)
	c.observe(rep, instance)
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxPolicyBytes))
	if err != nil {
		return instance, fmt.Errorf("proxy: admin %s %s at %s: %w", method, route, rep.addr, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var e adminErrorBody
		msg := strings.TrimSpace(string(data))
		if json.Unmarshal(data, &e) == nil && e.Error != "" {
			msg = e.Error
		}
		se := &statusError{method: method, path: route, addr: rep.addr, status: resp.Status, code: resp.StatusCode, msg: msg}
		if se.code >= 500 {
			c.reached(rep, se)
		} else {
			c.reached(rep, nil)
		}
		return instance, se
	}
	c.reached(rep, nil)
	if out == nil {
		return instance, nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return instance, fmt.Errorf("proxy: admin %s %s at %s: decode response: %w", method, route, rep.addr, err)
	}
	return instance, nil
}
