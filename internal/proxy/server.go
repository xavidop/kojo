package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/xavidop/kojo/internal/netguard"
)

// Defaults for Options.
const (
	DefaultListen      = ":3128"
	DefaultAdminListen = ":3129"
	// DefaultSyncSettle is the SyncSettle of `kojo proxy`: longer than a
	// Client takes to find a new replica (DefaultResolveInterval) and check
	// it (DefaultCheckInterval).
	DefaultSyncSettle = 10 * time.Second
	// DefaultMaxConnsPerSandbox is Options.MaxConnsPerSandbox when it is 0:
	// more than a package manager opens at once (npm keeps up to 15 sockets
	// per registry, Docker pulls three layers at a time).
	DefaultMaxConnsPerSandbox = 64
	// DefaultIdleTimeout is Options.IdleTimeout when it is 0.
	DefaultIdleTimeout = 5 * time.Minute
)

// Reasons a Decision carries. They are also the values of the decision label
// of kojo_proxy_requests_total.
const (
	// ReasonAllowed: the host is on the sandbox's allowlist.
	ReasonAllowed = "allowed"
	// ReasonDeniedHost: the host is not on the allowlist (HTTP 403).
	ReasonDeniedHost = "denied_host"
	// ReasonUnauthenticated: no or wrong proxy credentials (HTTP 407).
	ReasonUnauthenticated = "unauthenticated"
	// ReasonBlockedAddress: the host is allowlisted but resolves to a
	// non-public address (HTTP 403).
	ReasonBlockedAddress = "blocked_address"
	// ReasonTooManyConnections: the sandbox already has
	// Options.MaxConnsPerSandbox connections open through the proxy
	// (HTTP 429).
	ReasonTooManyConnections = "too_many_connections"
)

// Decision is what the proxy decided about one request. OnDecision receives
// one per plain-HTTP request, per request inside an intercepted TLS
// connection, and per CONNECT that is denied or tunneled blindly. It never
// carries a header value or a token.
type Decision struct {
	Time time.Time
	// SandboxID is the proxy username. For ReasonUnauthenticated it is the
	// name the client claimed, which nothing has verified: any bytes, up to
	// 128. A name that is not printable ASCII is written escaped
	// (shownName), so that it reads like no sandbox's ID and cannot turn
	// the rest of a log line or an audit entry around.
	SandboxID string
	// Method is the HTTP method, CONNECT for a tunnel.
	Method string
	// Host is the destination hostname, its letters A to Z lower-cased,
	// without a port. A host that holds a byte outside ASCII or a '%' is
	// written escaped (shownHost), so that, refused, it reads like no
	// allowlisted name in a log line or an audit entry.
	Host string
	// Port is the destination port: the one named in the request, else 443
	// for CONNECT and 80 for a plain HTTP request.
	Port    string
	Allowed bool
	// Reason is one of the Reason constants.
	Reason string
	// Injected lists the names of the credentials set on the request.
	Injected []string
	// Intercepted reports whether the proxy terminated TLS for the request.
	Intercepted bool
}

// Target is the destination as an allowlist entry would name it: the host
// alone for ports 443 and 80, which an entry without a port allows, else
// host:port.
func (d Decision) Target() string {
	if d.Port == "" || d.Port == "443" || d.Port == "80" {
		return d.Host
	}
	return net.JoinHostPort(d.Host, d.Port)
}

// Options configure a Server.
type Options struct {
	// Listen is the address Run serves the proxy on. Default ":3128".
	Listen string
	// AdminListen is the address Run serves the admin API on. Empty means
	// Run starts no admin listener (the embedded mode, where the core calls
	// the Server directly).
	AdminListen string
	// AdvertiseURL is the proxy address as sandboxes see it: http://host:port
	// without userinfo. Endpoint returns it. When empty, it is derived from
	// the listener, which is only right when sandboxes share the proxy's
	// network namespace.
	AdvertiseURL string
	// CA signs the certificates of intercepted hosts. A nil CA is generated
	// in memory.
	CA *CA
	// AdminToken is the bearer token of the admin API. The admin API does not
	// start without one.
	AdminToken string
	// Logger receives one line per decision at debug level and errors at
	// warn level. Header values and tokens are never logged. Default: discard.
	Logger *slog.Logger
	// AllowPrivate lets the proxy connect to loopback and private addresses
	// for every host. It turns off the SSRF guard for those; PrivateHosts is
	// the narrower way to reach a forge on a private network. Link-local
	// addresses (169.254.0.0/16, fe80::/10, 224.0.0.0/24, and ff02::/16
	// with any flag bits, ff12::/16 to fff2::/16) and the metadata
	// addresses 100.100.100.200 and fd00:ec2::254 stay refused.
	AllowPrivate bool
	// PrivateHosts are hostnames, or "*.domain" patterns, that may resolve to
	// loopback and private addresses: a forge on a private network. Every
	// other host must resolve to public addresses only. Link-local and
	// metadata addresses stay refused for these too. The address checked is
	// the address dialed, as for every host.
	PrivateHosts []string
	// OnDecision is called for every decision, from the goroutine serving the
	// request. It feeds the audit log and must not block.
	OnDecision func(Decision)
	// Registerer receives kojo_proxy_requests_total{decision}. Nil means no
	// metrics.
	Registerer prometheus.Registerer
	// Resolver replaces the system DNS resolver for upstream hosts. The
	// addresses it returns go through the same SSRF guard.
	Resolver Resolver
	// UpstreamRoots are the roots upstream certificates are verified against
	// on intercepted connections. Nil means the system roots. Set it for a
	// forge with a private CA.
	UpstreamRoots *x509.CertPool
	// DialTimeout bounds one upstream connection attempt. Default 15s.
	DialTimeout time.Duration
	// SyncTimeout is how long a new proxy waits for a kōjō server to send
	// it the sandbox policies before Ready reports it ready anyway. Until
	// then a replica of a remote proxy takes no sandbox traffic. Zero means
	// ready at once, which is what an embedded proxy wants.
	SyncTimeout time.Duration
	// SyncSettle is how long Ready still waits after the first kōjō server
	// said it had sent everything (MarkSynced), so that the other kōjō
	// servers, which find a new replica within seconds of each other, send
	// theirs too.
	SyncSettle time.Duration
	// MaxConnsPerSandbox bounds what one sandbox has open through the proxy
	// at once: tunnels, intercepted connections and plain HTTP requests in
	// flight. One more is refused with 429, so one sandbox cannot take the
	// connections and file descriptors of the process the proxy runs in
	// (`kojo serve` in embedded mode) from the others. 0 or less means
	// DefaultMaxConnsPerSandbox.
	MaxConnsPerSandbox int
	// IdleTimeout ends a tunnel through which no byte has gone either way
	// for that long, and closes a sandbox's keep-alive connection to the
	// proxy after that long without a request. 0 or less means
	// DefaultIdleTimeout.
	IdleTimeout time.Duration
}

// Server is kojo-proxy: an HTTP forward proxy that only lets a sandbox reach
// the hosts on its allowlist and sets real credentials on those requests.
//
// It is the single point where secrets meet untrusted traffic. A sandbox
// authenticates with its ID and token, which select its Policy and nothing
// else. Everything not allowlisted is refused, including every request
// without a policy. For hosts that have a credential the proxy terminates
// TLS with a certificate signed by its CA and rewrites the credential
// header; every other allowlisted host gets a blind tunnel the proxy cannot
// read.
//
// A Server is safe for concurrent use. Close releases what it holds.
type Server struct {
	opts      Options
	log       *slog.Logger
	ca        *CA
	guard     *guard
	transport *http.Transport
	forward   *httputil.ReverseProxy
	requests  *prometheus.CounterVec
	// instance is random and new on every start. A client that sees it
	// change knows the policies it set are gone.
	instance string
	// started is when New built the Server; now reads the clock.
	started time.Time
	now     func() time.Time

	mu       sync.RWMutex
	policies map[string]*rules
	bound    string // proxy address derived from the listener Serve got
	// synced is when a kōjō server first said it had sent this instance
	// every policy it remembers; zero until then.
	synced time.Time

	mitmOnce sync.Once
	mitmLn   *chanListener
	mitmSrv  *http.Server

	connMu sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool

	// open counts each sandbox's connections and requests in flight
	// (acquire, release).
	openMu sync.Mutex
	open   map[string]int
}

var _ Controller = (*Server)(nil)

// New builds a Server. It does not listen: call Run, Serve, or mount
// Handler.
func New(opts Options) (*Server, error) {
	if opts.AdvertiseURL != "" {
		if err := checkAdvertiseURL(opts.AdvertiseURL); err != nil {
			return nil, err
		}
		opts.AdvertiseURL = strings.TrimSuffix(opts.AdvertiseURL, "/")
	}
	if opts.AdminListen != "" && opts.AdminToken == "" {
		return nil, ErrNoAdminToken
	}
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.Resolver == nil {
		opts.Resolver = systemResolver
	}
	if opts.DialTimeout <= 0 {
		opts.DialTimeout = 15 * time.Second
	}
	if opts.MaxConnsPerSandbox <= 0 {
		opts.MaxConnsPerSandbox = DefaultMaxConnsPerSandbox
	}
	if opts.IdleTimeout <= 0 {
		opts.IdleTimeout = DefaultIdleTimeout
	}
	var privateHosts []string
	for _, h := range opts.PrivateHosts {
		pat, err := normalizePattern(h)
		if err != nil {
			return nil, fmt.Errorf("proxy: private host: %w", err)
		}
		privateHosts = append(privateHosts, pat)
	}
	ca := opts.CA
	if ca == nil {
		var err error
		if ca, err = newCA(); err != nil {
			return nil, err
		}
	}
	var id [12]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, fmt.Errorf("proxy: instance ID: %w", err)
	}
	s := &Server{
		opts:     opts,
		log:      opts.Logger,
		ca:       ca,
		instance: hex.EncodeToString(id[:]),
		started:  time.Now(),
		now:      time.Now,
		guard:    &guard{resolve: opts.Resolver, allowPrivate: opts.AllowPrivate, privateHosts: privateHosts, timeout: opts.DialTimeout},
		policies: map[string]*rules{},
		conns:    map[net.Conn]struct{}{},
		open:     map[string]int{},
	}
	s.transport = &http.Transport{
		// No Proxy: the proxy never chains through the environment's proxy,
		// which would move the SSRF check to someone else.
		DialContext:           s.guard.DialContext,
		TLSClientConfig:       &tls.Config{RootCAs: opts.UpstreamRoots, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	s.forward = &httputil.ReverseProxy{
		Rewrite:       s.rewrite,
		Transport:     decidingTransport{s},
		ErrorHandler:  s.forwardError,
		FlushInterval: -1,
		ErrorLog:      slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
	}
	if opts.Registerer != nil {
		c := prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "kojo_proxy_requests_total",
			Help: "Requests kojo-proxy decided on, by decision.",
		}, []string{"decision"})
		if err := opts.Registerer.Register(c); err != nil {
			var already prometheus.AlreadyRegisteredError
			if !errors.As(err, &already) {
				return nil, fmt.Errorf("proxy: register metrics: %w", err)
			}
			existing, ok := already.ExistingCollector.(*prometheus.CounterVec)
			if !ok {
				return nil, fmt.Errorf("proxy: register metrics: %w", err)
			}
			c = existing
		}
		s.requests = c
	}
	return s, nil
}

func checkAdvertiseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("proxy: advertise URL: %w", err)
	}
	if u.Scheme != "http" || u.Host == "" || u.User != nil || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" {
		return fmt.Errorf("proxy: advertise URL %q must look like http://host:port", raw)
	}
	return nil
}

// CA returns the authority that signs intercepted hosts.
func (s *Server) CA() *CA { return s.ca }

// Set creates or replaces the policy of p.SandboxID. It takes effect on the
// next request, also on connections that are already open. No Restore
// replaces a policy set this way.
func (s *Server) Set(_ context.Context, p Policy) error {
	return s.setAt(p, time.Time{})
}

// setAt is Set for a policy a client set at setAt, by its clock: a Restore
// from an earlier time does not replace it, a later one does.
func (s *Server) setAt(p Policy, setAt time.Time) error {
	r, err := compile(p)
	if err != nil {
		return err
	}
	r.setAt = setAt
	s.mu.Lock()
	s.policies[r.sandboxID] = r
	s.mu.Unlock()
	s.log.Debug("proxy policy set", "sandbox", r.sandboxID, "hosts", len(r.allow), "credentials", len(r.creds))
	return nil
}

// Restore is Set for a policy a client sends again, which it set at setAt:
// after this proxy started, or because this replica missed the Set. It
// applies the policy only when the proxy holds none for the sandbox, or
// holds one set at an earlier or the same setAt, and reports whether it
// did. A policy set without a time (Set) is never replaced. Two kōjō
// replicas that both remember a sandbox (its session moved) therefore end
// with the policy the later one set, whichever arrives first, and a replica
// that missed a Set takes it late without undoing a newer one.
func (s *Server) Restore(_ context.Context, p Policy, setAt time.Time) (bool, error) {
	if setAt.IsZero() {
		return false, errors.New("proxy: a restored policy needs the time it was set")
	}
	r, err := compile(p)
	if err != nil {
		return false, err
	}
	r.setAt = setAt
	s.mu.Lock()
	held := s.policies[r.sandboxID]
	if held != nil && (held.setAt.IsZero() || held.setAt.After(setAt)) {
		s.mu.Unlock()
		s.log.Debug("proxy policy not restored: a newer one is held", "sandbox", r.sandboxID)
		return false, nil
	}
	s.policies[r.sandboxID] = r
	s.mu.Unlock()
	s.log.Debug("proxy policy restored", "sandbox", r.sandboxID, "hosts", len(r.allow), "credentials", len(r.creds))
	return true, nil
}

// Instance identifies this run of the proxy. It is random and new on every
// start, so a client that sees it change knows the proxy has lost the
// policies it was given.
func (s *Server) Instance() string { return s.instance }

// MarkSynced records that a kōjō server has sent this proxy every policy it
// remembers. instance is the instance the server sent them to: a proxy
// that restarted in between is not synced by it, and MarkSynced returns an
// error.
func (s *Server) MarkSynced(instance string) error {
	if instance != s.instance {
		return fmt.Errorf("proxy: this is instance %s, not %q: send the policies again", s.instance, instance)
	}
	s.mu.Lock()
	first := s.synced.IsZero()
	if first {
		s.synced = s.now()
	}
	s.mu.Unlock()
	if first {
		s.log.Info("a kōjō server sent kojo-proxy the sandbox policies", "instance", s.instance, "settle", s.opts.SyncSettle)
	}
	return nil
}

// Ready reports whether this proxy should take sandbox traffic: with
// Options.SyncTimeout set, once a kōjō server has marked it synced and
// Options.SyncSettle has passed since, or once SyncTimeout has passed since
// it started, whichever comes first. A proxy no kōjō server reached by then
// holds no policy, so all it can do is refuse.
func (s *Server) Ready() bool {
	if s.opts.SyncTimeout <= 0 {
		return true
	}
	now := s.now()
	if now.Sub(s.started) >= s.opts.SyncTimeout {
		return true
	}
	s.mu.RLock()
	synced := s.synced
	s.mu.RUnlock()
	return !synced.IsZero() && now.Sub(synced) >= s.opts.SyncSettle
}

// Status is what the admin API's GET /v1/status answers.
type Status struct {
	// Instance is the proxy's Instance.
	Instance string `json:"instance"`
	// Ready is the proxy's Ready.
	Ready bool `json:"ready"`
	// Synced reports whether a kōjō server has marked this instance synced.
	Synced bool `json:"synced"`
	// Policies is how many sandbox policies the proxy holds, from every
	// kōjō server.
	Policies int `json:"policies"`
}

// Status returns the proxy's instance, readiness and policy count.
func (s *Server) Status() Status {
	s.mu.RLock()
	n, synced := len(s.policies), !s.synced.IsZero()
	s.mu.RUnlock()
	return Status{Instance: s.instance, Ready: s.Ready(), Synced: synced, Policies: n}
}

// Delete forgets a sandbox: its next request gets 407. Deleting an unknown
// sandbox is not an error.
func (s *Server) Delete(_ context.Context, sandboxID string) error {
	s.mu.Lock()
	delete(s.policies, sandboxID)
	s.mu.Unlock()
	s.log.Debug("proxy policy deleted", "sandbox", sandboxID)
	return nil
}

// Endpoint returns the address and CA sandboxes use.
func (s *Server) Endpoint(context.Context) (Endpoint, error) {
	u := s.opts.AdvertiseURL
	if u == "" {
		s.mu.RLock()
		u = s.bound
		s.mu.RUnlock()
	}
	if u == "" {
		return Endpoint{}, errors.New("proxy: no advertise URL: set Options.AdvertiseURL, or call Serve first")
	}
	return Endpoint{URL: u, CACertPEM: s.ca.CertPEM()}, nil
}

func (s *Server) policy(sandboxID string) *rules {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policies[sandboxID]
}

// Handler returns the proxy itself: absolute-URI requests and CONNECT. It
// also answers GET /healthz, so a driver can check that a sandbox reaches
// the proxy. A server that mounts it must support http.Hijacker, as
// net/http's HTTP/1 server and httptest do.
func (s *Server) Handler() http.Handler { return http.HandlerFunc(s.serveProxy) }

// HealthBody is the body of GET /healthz on the proxy and admin listeners.
const HealthBody = "kojo-proxy ok\n"

func (s *Server) serveProxy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect && !r.URL.IsAbs() {
		if r.URL.Path == "/healthz" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, HealthBody)
			return
		}
		http.Error(w, "kojo-proxy: this is a forward proxy; send an absolute URL or CONNECT", http.StatusBadRequest)
		return
	}

	host, port, authority := target(r)
	pol, claimed := s.authenticate(r)
	if pol == nil {
		s.decide(Decision{SandboxID: claimed, Method: r.Method, Host: host, Port: port, Reason: ReasonUnauthenticated})
		w.Header().Set("Proxy-Authenticate", `Basic realm="kojo-proxy"`)
		http.Error(w, "kojo-proxy: proxy authentication required", http.StatusProxyAuthRequired)
		return
	}
	if host == "" {
		http.Error(w, "kojo-proxy: request has no host", http.StatusBadRequest)
		return
	}
	if !pol.allows(host, port) {
		s.decide(Decision{SandboxID: pol.sandboxID, Method: r.Method, Host: host, Port: port, Reason: ReasonDeniedHost})
		http.Error(w, denyMessage(host, port, pol.sandboxID), http.StatusForbidden)
		return
	}
	if !s.acquire(pol.sandboxID) {
		s.decide(Decision{SandboxID: pol.sandboxID, Method: r.Method, Host: host, Port: port, Reason: ReasonTooManyConnections})
		http.Error(w, fmt.Sprintf("kojo-proxy: sandbox %q has %d connections open through the proxy, the most it may; close one and retry",
			pol.sandboxID, s.opts.MaxConnsPerSandbox), http.StatusTooManyRequests)
		return
	}
	release := sync.OnceFunc(func() { s.release(pol.sandboxID) })

	switch {
	case r.Method == http.MethodConnect && pol.intercepts(host, port):
		// The slot is held until the intercepted connection closes.
		s.intercept(w, pol, host, port, authority, release)
	case r.Method == http.MethodConnect:
		defer release()
		s.tunnel(w, r, pol, host, port, authority)
	case r.URL.Scheme == "http":
		defer release()
		info := &flow{sandboxID: pol.sandboxID, host: host, port: port, scheme: "http", authority: r.URL.Host, pol: pol}
		s.forward.ServeHTTP(w, r.WithContext(withFlow(r.Context(), info)))
	default:
		release()
		http.Error(w, "kojo-proxy: use CONNECT for "+r.URL.Scheme+" URLs", http.StatusBadRequest)
	}
}

// acquire takes one of the sandbox's MaxConnsPerSandbox slots, and reports
// false when they are all taken.
func (s *Server) acquire(sandboxID string) bool {
	s.openMu.Lock()
	defer s.openMu.Unlock()
	if s.open[sandboxID] >= s.opts.MaxConnsPerSandbox {
		return false
	}
	s.open[sandboxID]++
	return true
}

// release gives a slot back.
func (s *Server) release(sandboxID string) {
	s.openMu.Lock()
	defer s.openMu.Unlock()
	if s.open[sandboxID]--; s.open[sandboxID] <= 0 {
		delete(s.open, sandboxID)
	}
}

func denyMessage(host, port, sandboxID string) string {
	return fmt.Sprintf("kojo-proxy: egress to %q is not allowed for sandbox %s: the host is not on its allowlist for that port (an entry without a port allows 443 and 80)", net.JoinHostPort(shownHost(host), port), sandboxID)
}

// shownHost is a request's host as a decision, a log line and a message
// show it: as it is when it is in ASCII, else with each byte outside ASCII
// (and each control character or space) written as %XX
// (netguard.Printable). Raw, a refused evil.kojo-cİ.example would read
// like the allowlisted evil.kojo-ci.example, and U+202E would turn the
// rest of the line around.
func shownHost(host string) string {
	if netguard.ASCIIHost(host) {
		return host
	}
	return netguard.Printable(host)
}

// shownName is a sandbox name as a decision, a log line and the audit
// entry's actor (sandbox:<name>) show it: as it is when every byte is
// printable ASCII (a space included) other than '%', else written as
// netguard.Printable writes it. A name a request claimed without authenticating is any bytes
// the client chose; a sandbox's own ID, kōjō's, is always printable ASCII
// and so shown as it is. Only what is recorded is escaped: the policy is
// looked up with the name as it came.
func shownName(name string) string {
	for i := range len(name) {
		if c := name[i]; c < ' ' || c > '~' || c == '%' {
			return netguard.Printable(name)
		}
	}
	return name
}

// target returns the destination of a proxy request: the hostname and port
// for matching, and host:port for dialing. A request without a port is for
// 443 (CONNECT) or 80 (a plain HTTP request).
func target(r *http.Request) (host, port, authority string) {
	authority = r.Host
	port = "443"
	if r.Method != http.MethodConnect {
		authority, port = r.URL.Host, "80"
	}
	h, p, err := net.SplitHostPort(authority)
	if err != nil {
		h = authority
		if r.Method == http.MethodConnect {
			authority = net.JoinHostPort(strings.Trim(authority, "[]"), "443")
		}
	} else {
		port = p
	}
	return normalizeHost(h), port, authority
}

// authenticate returns the policy the request's Proxy-Authorization selects,
// or nil. The second result is the sandbox ID the client claimed.
func (s *Server) authenticate(r *http.Request) (*rules, string) {
	scheme, enc, ok := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return nil, ""
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(enc))
	if err != nil {
		return nil, ""
	}
	id, token, ok := strings.Cut(string(raw), ":")
	if !ok {
		return nil, ""
	}
	if len(id) > 128 {
		id = id[:128]
	}
	pol := s.policy(id)
	if pol == nil || !sameSecret(pol.token, token) {
		return nil, id
	}
	return pol, id
}

// sameSecret compares in constant time, without leaking the length.
func sameSecret(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// decide records a decision: metric, log, hook.
func (s *Server) decide(d Decision) {
	d.Host = shownHost(d.Host)
	d.SandboxID = shownName(d.SandboxID)
	d.Time = time.Now()
	d.Allowed = d.Reason == ReasonAllowed
	if s.requests != nil {
		s.requests.WithLabelValues(d.Reason).Inc()
	}
	s.log.Debug("proxy decision",
		"sandbox", d.SandboxID, "method", d.Method, "host", d.Host,
		"decision", d.Reason, "intercepted", d.Intercepted, "injected", d.Injected)
	if s.opts.OnDecision != nil {
		s.opts.OnDecision(d)
	}
}

// flow is what the proxy knows about one forwarded request.
type flow struct {
	sandboxID   string
	host        string // for matching
	port        string // for matching
	scheme      string // upstream scheme
	authority   string // upstream host[:port]
	pol         *rules
	intercepted bool
	injected    []string
}

type flowKey struct{}

func withFlow(ctx context.Context, f *flow) context.Context {
	return context.WithValue(ctx, flowKey{}, f)
}

func flowOf(ctx context.Context) *flow {
	f, _ := ctx.Value(flowKey{}).(*flow)
	return f
}

// rewrite points the outgoing request at the upstream the proxy chose and
// sets the credentials. The upstream never comes from a header the sandbox
// controls: for an intercepted connection it is the CONNECT target.
func (s *Server) rewrite(pr *httputil.ProxyRequest) {
	f := flowOf(pr.In.Context())
	pr.Out.URL.Scheme = f.scheme
	pr.Out.URL.Host = f.authority
	pr.Out.Host = f.authority
	pr.Out.Header.Del("Proxy-Authorization")
	pr.Out.Header.Del("Proxy-Connection")
	for _, c := range f.pol.credentialsFor(f.host, f.port, time.Now()) {
		// A read-only credential is not set on a request that could write.
		// The request still goes out, without it.
		if c.ReadOnly && !readOnlyRequest(pr.Out.Method, pr.Out.URL, c.GitFetch) {
			continue
		}
		if inject(pr.Out.Header, c) {
			f.injected = append(f.injected, c.Name)
		}
	}
}

// decidingTransport records the decision of a forwarded request once the
// dial has passed or failed the SSRF guard.
type decidingTransport struct{ s *Server }

func (t decidingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	f := flowOf(req.Context())
	resp, err := t.s.transport.RoundTrip(req)
	d := Decision{SandboxID: f.sandboxID, Method: req.Method, Host: f.host, Port: f.port, Reason: ReasonAllowed, Injected: f.injected, Intercepted: f.intercepted}
	if errors.Is(err, ErrBlockedAddress) {
		d.Reason, d.Injected = ReasonBlockedAddress, nil
	}
	t.s.decide(d)
	return resp, err
}

func (s *Server) forwardError(w http.ResponseWriter, r *http.Request, err error) {
	f := flowOf(r.Context())
	if errors.Is(err, ErrBlockedAddress) {
		http.Error(w, blockedMessage(f.host), http.StatusForbidden)
		return
	}
	if r.Context().Err() == nil {
		s.log.Warn("proxy upstream request failed", "sandbox", f.sandboxID, "host", f.host, "error", err.Error())
	}
	http.Error(w, fmt.Sprintf("kojo-proxy: request to %q failed: %v", f.host, err), http.StatusBadGateway)
}

func blockedMessage(host string) string {
	return fmt.Sprintf("kojo-proxy: %q resolves to a non-public address, which the proxy does not connect to", host)
}

// tunnel connects a CONNECT request to its destination and copies bytes both
// ways. The proxy cannot read the stream and injects nothing.
func (s *Server) tunnel(w http.ResponseWriter, r *http.Request, pol *rules, host, port, authority string) {
	upstream, err := s.guard.DialContext(r.Context(), "tcp", authority)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			s.decide(Decision{SandboxID: pol.sandboxID, Method: r.Method, Host: host, Port: port, Reason: ReasonBlockedAddress})
			http.Error(w, blockedMessage(host), http.StatusForbidden)
			return
		}
		s.decide(Decision{SandboxID: pol.sandboxID, Method: r.Method, Host: host, Port: port, Reason: ReasonAllowed})
		http.Error(w, fmt.Sprintf("kojo-proxy: cannot connect to %q: %v", host, err), http.StatusBadGateway)
		return
	}
	s.decide(Decision{SandboxID: pol.sandboxID, Method: r.Method, Host: host, Port: port, Reason: ReasonAllowed})
	client, err := s.hijack(w)
	if err != nil {
		_ = upstream.Close()
		return
	}
	if !s.track(client, upstream) {
		return
	}
	defer s.untrack(client, upstream)
	relay(client, upstream, s.opts.IdleTimeout)
}

// relay copies bytes both ways between a and b until both directions have
// ended, or until no byte has gone either way for idle: then it closes
// both. A direction waiting on a quiet peer is not idle while the other
// one moves, so a long download with nothing sent the other way goes on.
// A write that cannot go out for idle ends the tunnel too.
func relay(a, b net.Conn, idle time.Duration) {
	var last atomic.Int64
	touch := func() { last.Store(time.Now().UnixNano()) }
	quiet := func() bool { return time.Since(time.Unix(0, last.Load())) >= idle }
	touch()
	done := make(chan struct{}, 2)
	pipe := func(dst, src net.Conn) {
		defer func() { done <- struct{}{} }()
		buf := make([]byte, 32<<10)
		for {
			_ = src.SetReadDeadline(time.Now().Add(idle))
			n, err := src.Read(buf)
			if n > 0 {
				touch()
				_ = dst.SetWriteDeadline(time.Now().Add(idle))
				if _, werr := dst.Write(buf[:n]); werr != nil {
					_ = a.Close()
					_ = b.Close()
					return
				}
				touch()
			}
			if err == nil {
				continue
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				if !quiet() {
					continue
				}
				// Idle both ways.
				_ = a.Close()
				_ = b.Close()
				return
			}
			// Half-close, so the other direction can still drain.
			if cw, ok := dst.(interface{ CloseWrite() error }); ok {
				_ = cw.CloseWrite()
			} else {
				_ = dst.Close()
			}
			return
		}
	}
	go pipe(b, a)
	go pipe(a, b)
	<-done
	<-done
}

// hijack takes over the client connection of a CONNECT request and answers
// 200. The returned conn reads the bytes the server had already buffered.
func (s *Server) hijack(w http.ResponseWriter) (net.Conn, error) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "kojo-proxy: CONNECT is not supported on this connection", http.StatusInternalServerError)
		return nil, errors.New("proxy: connection cannot be hijacked")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		http.Error(w, "kojo-proxy: CONNECT failed", http.StatusInternalServerError)
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	if _, err := io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if n := rw.Reader.Buffered(); n > 0 {
		return &prefixConn{Conn: conn, r: io.MultiReader(io.LimitReader(rw.Reader, int64(n)), conn)}, nil
	}
	return conn, nil
}

// prefixConn is a conn whose first bytes were already read into a buffer.
type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite half-closes the underlying connection when it can.
func (c *prefixConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

// track registers open tunnel connections so Close can end them. It reports
// false, after closing them, when the server is already closed.
func (s *Server) track(conns ...net.Conn) bool {
	s.connMu.Lock()
	defer s.connMu.Unlock()
	if s.closed {
		for _, c := range conns {
			_ = c.Close()
		}
		return false
	}
	for _, c := range conns {
		s.conns[c] = struct{}{}
	}
	return true
}

func (s *Server) untrack(conns ...net.Conn) {
	s.connMu.Lock()
	for _, c := range conns {
		delete(s.conns, c)
	}
	s.connMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// intercept terminates TLS for a CONNECT to a host that has a credential,
// and serves the requests inside through the same policy checks. release
// gives the sandbox's connection slot back; it runs when the connection
// closes.
func (s *Server) intercept(w http.ResponseWriter, pol *rules, host, port, authority string, release func()) {
	leaf, err := s.ca.Leaf(host)
	if err != nil {
		release()
		s.log.Warn("proxy cannot sign a leaf certificate", "host", host, "error", err.Error())
		http.Error(w, "kojo-proxy: cannot intercept "+host, http.StatusInternalServerError)
		return
	}
	client, err := s.hijack(w)
	if err != nil {
		release()
		return
	}
	tlsConn := tls.Server(client, &tls.Config{
		Certificates: []tls.Certificate{*leaf},
		NextProtos:   []string{"http/1.1"},
		MinVersion:   tls.VersionTLS12,
	})
	hctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	err = tlsConn.HandshakeContext(hctx)
	cancel()
	if err != nil {
		// Most often a client that does not trust the proxy CA.
		s.log.Debug("proxy TLS handshake with the sandbox failed", "sandbox", pol.sandboxID, "host", host, "error", err.Error())
		_ = tlsConn.Close()
		release()
		return
	}
	authority = strings.TrimSuffix(authority, ":443")
	conn := &interceptedConn{Conn: tlsConn, sandboxID: pol.sandboxID, token: pol.token, host: host, port: port, authority: authority, release: release}
	if !s.mitmListener().deliver(conn) {
		_ = conn.Close()
	}
}

// interceptedConn is a TLS connection the proxy terminated, with what the
// CONNECT that opened it established.
type interceptedConn struct {
	net.Conn
	sandboxID string
	token     string
	host      string
	port      string
	authority string
	release   func() // gives the sandbox's slot back, once
}

// Close closes the connection and gives the sandbox's slot back.
func (c *interceptedConn) Close() error {
	err := c.Conn.Close()
	c.release()
	return err
}

type interceptedKey struct{}

// mitmListener starts, once, the HTTP server that serves intercepted
// connections.
func (s *Server) mitmListener() *chanListener {
	s.mitmOnce.Do(func() {
		s.mitmLn = newChanListener()
		s.mitmSrv = &http.Server{
			Handler:           http.HandlerFunc(s.serveIntercepted),
			ReadHeaderTimeout: 30 * time.Second,
			IdleTimeout:       2 * time.Minute,
			ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelDebug),
			ConnContext: func(ctx context.Context, c net.Conn) context.Context {
				return context.WithValue(ctx, interceptedKey{}, c)
			},
		}
		go func() { _ = s.mitmSrv.Serve(s.mitmLn) }()
	})
	return s.mitmLn
}

// serveIntercepted handles one request read from an intercepted connection.
// The policy is looked up again for each request, so a replaced or deleted
// policy applies to connections that are already open.
func (s *Server) serveIntercepted(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Context().Value(interceptedKey{}).(*interceptedConn)
	if c == nil {
		http.Error(w, "kojo-proxy: internal error", http.StatusInternalServerError)
		return
	}
	pol := s.policy(c.sandboxID)
	if pol == nil || !sameSecret(pol.token, c.token) {
		s.decide(Decision{SandboxID: c.sandboxID, Method: r.Method, Host: c.host, Port: c.port, Reason: ReasonUnauthenticated, Intercepted: true})
		w.Header().Set("Connection", "close")
		http.Error(w, "kojo-proxy: the policy of this sandbox is gone; reconnect", http.StatusForbidden)
		return
	}
	if !pol.allows(c.host, c.port) {
		s.decide(Decision{SandboxID: c.sandboxID, Method: r.Method, Host: c.host, Port: c.port, Reason: ReasonDeniedHost, Intercepted: true})
		w.Header().Set("Connection", "close")
		http.Error(w, denyMessage(c.host, c.port, c.sandboxID), http.StatusForbidden)
		return
	}
	info := &flow{sandboxID: c.sandboxID, host: c.host, port: c.port, scheme: "https", authority: c.authority, pol: pol, intercepted: true}
	// Only the path and query of the inner request are used.
	r.URL.Scheme, r.URL.Host, r.URL.User = "", "", nil
	s.forward.ServeHTTP(w, r.WithContext(withFlow(r.Context(), info)))
}

// chanListener feeds connections accepted elsewhere to an http.Server.
type chanListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), done: make(chan struct{})}
}

// deliver hands a connection to the server. It reports false when the
// listener is closed.
func (l *chanListener) deliver(c net.Conn) bool {
	select {
	case l.conns <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return chanAddr{} }

type chanAddr struct{}

func (chanAddr) Network() string { return "kojo-proxy" }
func (chanAddr) String() string  { return "intercepted" }

// Close ends open tunnels and intercepted connections and releases idle
// upstream connections. A server that only mounts Handler calls it when it
// is done; Run and Serve call it themselves.
func (s *Server) Close() error {
	s.connMu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.conns = map[net.Conn]struct{}{}
	s.connMu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	// Make sure the intercept server exists, so closing is not racing a
	// first CONNECT that would start it afterwards.
	ln := s.mitmListener()
	_ = ln.Close()
	_ = s.mitmSrv.Close()
	s.transport.CloseIdleConnections()
	return nil
}

// Run listens on Options.Listen, and on Options.AdminListen when it is set,
// and serves until ctx ends.
func (s *Server) Run(ctx context.Context) error {
	listen := s.opts.Listen
	if listen == "" {
		listen = DefaultListen
	}
	var lc net.ListenConfig
	proxyLn, err := lc.Listen(ctx, "tcp", listen)
	if err != nil {
		return fmt.Errorf("proxy: listen: %w", err)
	}
	var adminLn net.Listener
	if s.opts.AdminListen != "" {
		adminLn, err = lc.Listen(ctx, "tcp", s.opts.AdminListen)
		if err != nil {
			_ = proxyLn.Close()
			return fmt.Errorf("proxy: admin listen: %w", err)
		}
	}
	return s.Serve(ctx, proxyLn, adminLn)
}

// Serve serves the proxy on proxyLn and, when adminLn is not nil, the admin
// API on adminLn, until ctx ends. It closes both listeners and the Server.
// It returns nil when ctx ended and the error of the listener that failed
// otherwise.
func (s *Server) Serve(ctx context.Context, proxyLn, adminLn net.Listener) error {
	defer func() { _ = s.Close() }()
	errLog := slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)
	// ReadHeaderTimeout bounds a client that never finishes a request's
	// headers; IdleTimeout a keep-alive connection that sends nothing more.
	servers := []*http.Server{{Handler: s.Handler(), ReadHeaderTimeout: 30 * time.Second, IdleTimeout: s.opts.IdleTimeout, ErrorLog: errLog}}
	listeners := []net.Listener{proxyLn}
	if adminLn != nil {
		admin, err := s.AdminHandler()
		if err != nil {
			_ = proxyLn.Close()
			_ = adminLn.Close()
			return err
		}
		servers = append(servers, &http.Server{Handler: admin, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: s.opts.IdleTimeout, ErrorLog: errLog})
		listeners = append(listeners, adminLn)
	}
	s.mu.Lock()
	s.bound = boundURL(proxyLn.Addr())
	s.mu.Unlock()
	s.log.Info("kojo-proxy listening", "proxy", proxyLn.Addr().String(), "admin", adminLn != nil, "allow_private", s.opts.AllowPrivate)

	errs := make(chan error, len(servers))
	for i, srv := range servers {
		go func() { errs <- srv.Serve(listeners[i]) }()
	}
	var failed error
	select {
	case <-ctx.Done():
	case failed = <-errs:
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
	}
	if failed != nil && !errors.Is(failed, http.ErrServerClosed) {
		return fmt.Errorf("proxy: serve: %w", failed)
	}
	return nil
}

// boundURL turns a listener address into a proxy URL. A wildcard address
// becomes loopback, which is only right inside the proxy's own network
// namespace: deployments set Options.AdvertiseURL.
func boundURL(a net.Addr) string {
	host, port, err := net.SplitHostPort(a.String())
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}
