// Package e2btest is an in-process E2B-compatible service for tests: the
// control API and envd behind one HTTP server, as far as the e2b driver uses
// them (see internal/sandbox/e2b/api.go).
//
// It isolates nothing. A sandbox is a directory on the machine running the
// tests and its processes are processes of that machine, started through
// /bin/sh as envd starts them. Where a real sandbox has its own filesystem,
// the service maps paths: a working directory, an upload path, and every
// argument or environment value that is an absolute path under one of the
// sandbox's own directories (Options.MapDirs) point into the sandbox's
// directory. A path inside a script's text is not mapped: it is this
// machine's. The driver therefore passes every path it writes to as an
// argument, and its scripts only read fixed paths (/proc, the system's CA
// bundle).
//
// Two things differ from a real service on purpose, and both are options:
//
//   - A signal sent to a process reaches its whole process group, where the
//     real envd signals one process. The driver finds a command's children
//     through /proc, which the machine running the tests may not have
//     (macOS). Options.SignalOneProcess gives the real behaviour.
//   - The egress rules of a sandbox are stored and reported, not enforced:
//     a process of this machine cannot be fenced in from here.
package e2btest

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Defaults of Options.
const (
	DefaultAPIKey      = "e2b_test_0123456789abcdef"
	DefaultTemplate    = "kojo-test"
	DefaultEnvdVersion = "0.12.1"
)

// Options configure the service.
type Options struct {
	// APIKey is the key the control API accepts. Default DefaultAPIKey.
	APIKey string
	// Templates are the templates a sandbox can be created from. Default
	// DefaultTemplate.
	Templates []string
	// EnvdVersion is the version every sandbox reports. Default
	// DefaultEnvdVersion.
	EnvdVersion string
	// MaxTimeout is the longest timeout a create may ask for, as a plan
	// limits it. Default 24 hours.
	MaxTimeout time.Duration
	// IgnoreNetwork makes the service behave like one without egress rules:
	// a create's network fields are dropped without an error, a get reports
	// none, and replacing the rules answers 404.
	IgnoreNetwork bool
	// SignalOneProcess makes a signal reach only the process it names, as
	// the real envd does.
	SignalOneProcess bool
	// MapDirs are the top-level directories of a sandbox whose paths are
	// mapped into the sandbox's directory. Default: workspace, tmp, home and
	// etc.
	MapDirs []string
}

// Call is one request the service received.
type Call struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	// Body is the request body of a control API call or of a process call.
	// Uploads are not kept.
	Body []byte
}

// Sandbox is what the service knows about one sandbox.
type Sandbox struct {
	ID         string
	TemplateID string
	Metadata   map[string]string
	EnvVars    map[string]string
	EndAt      time.Time
	// AllowOut and DenyOut are the stored egress rules.
	AllowOut, DenyOut []string
	// AllowInternetAccess and AllowPublicTraffic are nil when not set.
	AllowInternetAccess *bool
	AllowPublicTraffic  *bool
	// Dir is the sandbox's directory on this machine.
	Dir string
}

// Service is a running fake.
type Service struct {
	// URL is the base of both the control API and envd: the driver's APIURL
	// and SandboxURL.
	URL string

	opts Options
	root string
	srv  *httptest.Server

	mu        sync.Mutex
	boxes     map[string]*box
	calls     []Call
	intercept func(w http.ResponseWriter, r *http.Request) bool
	lose      func(r *http.Request) bool
}

type box struct {
	Sandbox
	token   string
	started time.Time
	procs   map[uint32]*exec.Cmd
}

// New starts the service and stops it when the test ends.
func New(t testing.TB, o Options) *Service {
	t.Helper()
	if o.APIKey == "" {
		o.APIKey = DefaultAPIKey
	}
	if len(o.Templates) == 0 {
		o.Templates = []string{DefaultTemplate}
	}
	if o.EnvdVersion == "" {
		o.EnvdVersion = DefaultEnvdVersion
	}
	if o.MaxTimeout <= 0 {
		o.MaxTimeout = 24 * time.Hour
	}
	if len(o.MapDirs) == 0 {
		o.MapDirs = []string{"workspace", "tmp", "home", "etc"}
	}
	s := &Service{opts: o, root: t.TempDir(), boxes: map[string]*box{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	t.Cleanup(func() {
		s.mu.Lock()
		for _, b := range s.boxes {
			s.stopLocked(b)
		}
		s.boxes = map[string]*box{}
		s.mu.Unlock()
		s.srv.CloseClientConnections()
		s.srv.Close()
	})
	return s
}

// Root returns the directory that holds every sandbox's directory.
func (s *Service) Root() string { return s.root }

// APIKey returns the key the control API accepts.
func (s *Service) APIKey() string { return s.opts.APIKey }

// Calls returns the requests received so far.
func (s *Service) Calls() []Call {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Intercept installs a function that sees every request first. When it
// returns true it has answered the request. Nil removes it.
func (s *Service) Intercept(f func(w http.ResponseWriter, r *http.Request) bool) {
	s.mu.Lock()
	s.intercept = f
	s.mu.Unlock()
}

// LoseAnswer installs a function that picks requests whose answer is lost:
// the service handles such a request and the client gets a 502 instead of
// the result, as when a gateway gives up first. Nil removes it.
func (s *Service) LoseAnswer(f func(r *http.Request) bool) {
	s.mu.Lock()
	s.lose = f
	s.mu.Unlock()
}

// Sandboxes returns the sandboxes that are running.
func (s *Service) Sandboxes() []Sandbox {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	out := make([]Sandbox, 0, len(s.boxes))
	for _, b := range s.boxes {
		out = append(out, b.Sandbox)
	}
	slices.SortFunc(out, func(a, b Sandbox) int { return strings.Compare(a.ID, b.ID) })
	return out
}

// Sandbox returns one running sandbox.
func (s *Service) Sandbox(id string) (Sandbox, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	b, ok := s.boxes[id]
	if !ok {
		return Sandbox{}, false
	}
	return b.Sandbox, true
}

// Kill removes a sandbox as its timeout would.
func (s *Service) Kill(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b, ok := s.boxes[id]; ok {
		s.stopLocked(b)
		delete(s.boxes, id)
	}
}

// stopLocked kills a sandbox's processes and removes its directory.
func (s *Service) stopLocked(b *box) {
	for _, cmd := range b.procs {
		killGroup(cmd)
	}
	_ = os.RemoveAll(b.Dir)
}

// expireLocked removes the sandboxes whose timeout has passed.
func (s *Service) expireLocked() {
	now := time.Now()
	for id, b := range s.boxes {
		if now.After(b.EndAt) {
			s.stopLocked(b)
			delete(s.boxes, id)
		}
	}
}

func (s *Service) serve(w http.ResponseWriter, r *http.Request) {
	call := Call{Method: r.Method, Path: r.URL.Path, Query: r.URL.Query(), Header: r.Header.Clone()}
	if r.URL.Path != "/files" && r.Body != nil {
		call.Body, _ = io.ReadAll(io.LimitReader(r.Body, 8<<20))
		r.Body = io.NopCloser(bytes.NewReader(call.Body))
	}
	s.mu.Lock()
	s.calls = append(s.calls, call)
	intercept, lose := s.intercept, s.lose
	s.mu.Unlock()
	if intercept != nil && intercept(w, r) {
		return
	}
	if lose != nil && lose(r) {
		s.serveAPI(httptest.NewRecorder(), r)
		apiError(w, http.StatusBadGateway, "bad gateway")
		return
	}
	switch p := r.URL.Path; {
	case p == "/health" || p == "/files" || strings.HasPrefix(p, "/process.Process/"):
		s.serveEnvd(w, r)
	default:
		s.serveAPI(w, r)
	}
}

// --- control API ---

func apiError(w http.ResponseWriter, status int, format string, args ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "message": fmt.Sprintf(format, args...)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

var sandboxIDPattern = regexp.MustCompile(`^[a-z0-9]+$`)

func (s *Service) serveAPI(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-API-Key") != s.opts.APIKey {
		apiError(w, http.StatusUnauthorized, "Invalid API key")
		return
	}
	p := r.URL.Path
	switch {
	case p == "/v2/sandboxes" && r.Method == http.MethodPost:
		s.create(w, r)
	case p == "/v2/sandboxes" && r.Method == http.MethodGet:
		s.list(w, r)
	case strings.HasPrefix(p, "/sandboxes/"):
		id, rest, _ := strings.Cut(strings.TrimPrefix(p, "/sandboxes/"), "/")
		// The API takes "<id>-<client>" as well and uses the first part.
		parts := strings.Split(id, "-")
		if len(parts) > 2 || !sandboxIDPattern.MatchString(parts[0]) {
			apiError(w, http.StatusBadRequest, "Invalid sandbox ID")
			return
		}
		id = parts[0]
		switch {
		case rest == "" && r.Method == http.MethodGet:
			s.get(w, id)
		case rest == "" && r.Method == http.MethodDelete:
			s.kill(w, id)
		case rest == "network" && r.Method == http.MethodPut && !s.opts.IgnoreNetwork:
			s.setNetwork(w, r, id)
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

type networkBody struct {
	AllowOut           []string `json:"allowOut"`
	DenyOut            []string `json:"denyOut"`
	AllowPublicTraffic *bool    `json:"allowPublicTraffic"`
}

type createBody struct {
	TemplateID          string            `json:"templateID"`
	Timeout             *int32            `json:"timeout"`
	AutoPause           bool              `json:"autoPause"`
	Metadata            map[string]string `json:"metadata"`
	EnvVars             map[string]string `json:"envVars"`
	AllowInternetAccess *bool             `json:"allow_internet_access"`
	Network             *networkBody      `json:"network"`
}

// checkEgress applies the API's rules for allow and deny lists: addresses
// and CIDR blocks, and domain names in the allow list only.
func checkEgress(allow, deny []string) error {
	isAddr := func(v string) bool {
		if _, _, err := net.ParseCIDR(v); err == nil {
			return true
		}
		return net.ParseIP(v) != nil
	}
	for _, v := range deny {
		if !isAddr(v) {
			return fmt.Errorf("invalid denied CIDR %s", v)
		}
	}
	for _, v := range allow {
		if !isAddr(v) && !regexp.MustCompile(`^(\*\.)?[a-z0-9-]+(\.[a-z0-9-]+)+$`).MatchString(v) {
			return fmt.Errorf("invalid allowed address %s", v)
		}
	}
	return nil
}

func (s *Service) create(w http.ResponseWriter, r *http.Request) {
	var body createBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apiError(w, http.StatusBadRequest, "Error when parsing request: %s", err)
		return
	}
	if !slices.Contains(s.opts.Templates, body.TemplateID) {
		apiError(w, http.StatusNotFound, "template '%s' not found", body.TemplateID)
		return
	}
	timeout := 300 * time.Second
	if body.Timeout != nil {
		if *body.Timeout <= 0 {
			apiError(w, http.StatusBadRequest, "Timeout must be greater than 0")
			return
		}
		timeout = time.Duration(*body.Timeout) * time.Second
	}
	if timeout > s.opts.MaxTimeout {
		apiError(w, http.StatusBadRequest, "Timeout cannot be greater than %d hours", int(s.opts.MaxTimeout/time.Hour))
		return
	}
	if body.AutoPause {
		apiError(w, http.StatusBadRequest, "this service does not pause sandboxes")
		return
	}
	now := time.Now()
	b := &box{
		Sandbox: Sandbox{
			ID:         "i" + randomID(20),
			TemplateID: body.TemplateID,
			Metadata:   body.Metadata,
			EnvVars:    body.EnvVars,
			EndAt:      now.Add(timeout),
		},
		token:   randomID(32),
		started: now,
		procs:   map[uint32]*exec.Cmd{},
	}
	if !s.opts.IgnoreNetwork {
		b.AllowInternetAccess = body.AllowInternetAccess
		if n := body.Network; n != nil {
			if err := checkEgress(n.AllowOut, n.DenyOut); err != nil {
				apiError(w, http.StatusBadRequest, "%s", err)
				return
			}
			b.AllowOut, b.DenyOut, b.AllowPublicTraffic = n.AllowOut, n.DenyOut, n.AllowPublicTraffic
		}
	}
	b.Dir = filepath.Join(s.root, b.ID)
	for _, dir := range []string{"tmp", "home/user", "etc"} {
		if err := os.MkdirAll(filepath.Join(b.Dir, dir), 0o755); err != nil {
			apiError(w, http.StatusInternalServerError, "%s", err)
			return
		}
	}
	s.mu.Lock()
	s.boxes[b.ID] = b
	s.mu.Unlock()
	writeJSON(w, http.StatusCreated, map[string]any{
		"sandboxID":       b.ID,
		"templateID":      b.TemplateID,
		"clientID":        "",
		"envdVersion":     s.opts.EnvdVersion,
		"envdAccessToken": b.token,
		"domain":          nil,
	})
}

// detail is schema SandboxDetail, and ListedSandbox without the token and
// the network.
func (s *Service) detail(b *box, listed bool) map[string]any {
	d := map[string]any{
		"sandboxID":              b.ID,
		"templateID":             b.TemplateID,
		"clientID":               "",
		"startedAt":              b.started.UTC().Format(time.RFC3339Nano),
		"endAt":                  b.EndAt.UTC().Format(time.RFC3339Nano),
		"envdVersion":            s.opts.EnvdVersion,
		"cpuCount":               2,
		"memoryMB":               1024,
		"diskSizeMB":             8192,
		"state":                  "running",
		"pausedRetentionSeconds": nil,
		"expiresAt":              nil,
	}
	if b.Metadata != nil {
		d["metadata"] = b.Metadata
	}
	if listed {
		return d
	}
	d["envdAccessToken"] = b.token
	d["allowInternetAccess"] = b.AllowInternetAccess
	if b.AllowOut != nil || b.DenyOut != nil || b.AllowPublicTraffic != nil {
		n := map[string]any{}
		if b.AllowOut != nil {
			n["allowOut"] = b.AllowOut
		}
		if b.DenyOut != nil {
			n["denyOut"] = b.DenyOut
		}
		if b.AllowPublicTraffic != nil {
			n["allowPublicTraffic"] = *b.AllowPublicTraffic
		}
		d["network"] = n
	}
	return d
}

func (s *Service) get(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	b, ok := s.boxes[id]
	if !ok {
		apiError(w, http.StatusNotFound, "sandbox %q doesn't exist or you don't have access to it", id)
		return
	}
	writeJSON(w, http.StatusOK, s.detail(b, false))
}

func (s *Service) kill(w http.ResponseWriter, id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	b, ok := s.boxes[id]
	if !ok {
		apiError(w, http.StatusNotFound, "sandbox %q doesn't exist or you don't have access to it", id)
		return
	}
	s.stopLocked(b)
	delete(s.boxes, id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) setNetwork(w http.ResponseWriter, r *http.Request, id string) {
	var body struct {
		AllowOut            []string `json:"allowOut"`
		DenyOut             []string `json:"denyOut"`
		AllowInternetAccess *bool    `json:"allow_internet_access"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		apiError(w, http.StatusBadRequest, "Error when parsing request: %s", err)
		return
	}
	if err := checkEgress(body.AllowOut, body.DenyOut); err != nil {
		apiError(w, http.StatusBadRequest, "%s", err)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	b, ok := s.boxes[id]
	if !ok {
		apiError(w, http.StatusNotFound, "sandbox %q doesn't exist or you don't have access to it", id)
		return
	}
	// The update replaces the egress rules; a field left out is cleared.
	b.AllowOut, b.DenyOut = body.AllowOut, body.DenyOut
	if body.AllowInternetAccess != nil {
		b.AllowInternetAccess = body.AllowInternetAccess
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	filter, err := url.ParseQuery(q.Get("metadata"))
	if err != nil {
		apiError(w, http.StatusBadRequest, "error parsing metadata: %s", err)
		return
	}
	states := strings.Split(q.Get("state"), ",")
	if q.Get("state") != "" && !slices.Contains(states, "running") {
		writeJSON(w, http.StatusOK, []any{})
		return
	}
	limit := 100
	if v := q.Get("limit"); v != "" {
		if limit, err = strconv.Atoi(v); err != nil || limit < 1 || limit > 100 {
			apiError(w, http.StatusBadRequest, "invalid limit")
			return
		}
	}
	offset := 0
	if v := q.Get("nextToken"); v != "" {
		raw, err := base64.URLEncoding.DecodeString(v)
		if err == nil {
			offset, err = strconv.Atoi(string(raw))
		}
		if err != nil || offset < 0 {
			apiError(w, http.StatusBadRequest, "invalid next token")
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked()
	var matched []*box
	for _, b := range s.boxes {
		ok := true
		for k, v := range filter {
			if len(v) == 0 || b.Metadata[k] != v[0] {
				ok = false
			}
		}
		if ok {
			matched = append(matched, b)
		}
	}
	// Newest first, as the API orders a listing.
	slices.SortFunc(matched, func(a, b *box) int {
		if c := b.started.Compare(a.started); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	page := []any{}
	for i := offset; i < len(matched) && len(page) < limit; i++ {
		page = append(page, s.detail(matched[i], true))
	}
	if next := offset + len(page); next < len(matched) {
		w.Header().Set("X-Next-Token", base64.URLEncoding.EncodeToString([]byte(strconv.Itoa(next))))
	}
	writeJSON(w, http.StatusOK, page)
}

func randomID(n int) string {
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	for i, c := range raw {
		raw[i] = alphabet[int(c)%len(alphabet)]
	}
	return string(raw)
}

// --- envd ---

// connectError answers a Connect call that failed before it started.
func connectError(w http.ResponseWriter, status int, code, format string, args ...any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": code, "message": fmt.Sprintf(format, args...)})
}

// envdBox finds the sandbox an envd request is for and checks its token. It
// answers the request itself when there is none.
func (s *Service) envdBox(w http.ResponseWriter, r *http.Request) *box {
	id := r.Header.Get("E2b-Sandbox-Id")
	s.mu.Lock()
	s.expireLocked()
	b := s.boxes[id]
	s.mu.Unlock()
	if b == nil {
		// What the sandbox proxy answers for a sandbox that is not running.
		writeJSON(w, http.StatusBadGateway, map[string]any{"sandboxId": id, "message": "The sandbox was not found", "code": http.StatusBadGateway})
		return nil
	}
	if r.URL.Path != "/health" && r.Header.Get("X-Access-Token") != b.token {
		connectError(w, http.StatusUnauthorized, "unauthenticated", "invalid access token")
		return nil
	}
	return b
}

func (s *Service) serveEnvd(w http.ResponseWriter, r *http.Request) {
	b := s.envdBox(w, r)
	if b == nil {
		return
	}
	switch r.URL.Path {
	case "/health":
		w.WriteHeader(http.StatusNoContent)
	case "/files":
		s.upload(w, r, b)
	case "/process.Process/Start":
		s.start(w, r, b)
	case "/process.Process/SendSignal":
		s.signal(w, r, b)
	default:
		connectError(w, http.StatusNotFound, "unimplemented", "the fake does not implement %s", r.URL.Path)
	}
}

// hostPath maps an absolute sandbox path into the sandbox's directory. The
// mapping is lexical.
func (b *box) hostPath(p string) string {
	return filepath.Join(b.Dir, filepath.FromSlash(path.Clean("/"+p)))
}

// mapValue rewrites an argument or an environment value that names a path
// under one of the sandbox's own directories.
func (s *Service) mapValue(b *box, v string) string {
	if !path.IsAbs(v) {
		return v
	}
	clean := path.Clean(v)
	for _, dir := range s.opts.MapDirs {
		if clean == "/"+dir || strings.HasPrefix(clean, "/"+dir+"/") {
			return b.hostPath(clean)
		}
	}
	return v
}

func (s *Service) upload(w http.ResponseWriter, r *http.Request, b *box) {
	target := r.URL.Query().Get("path")
	if r.Method != http.MethodPost || !path.IsAbs(target) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": "an absolute path is required"})
		return
	}
	mr, err := r.MultipartReader()
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": "unsupported content type"})
		return
	}
	host := b.hostPath(target)
	wrote := false
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"code": 500, "message": "error parsing multipart form: " + err.Error()})
			return
		}
		if part.FormName() != "file" {
			continue
		}
		if err := writeFile(host, part); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"code": 500, "message": err.Error()})
			return
		}
		wrote = true
	}
	if !wrote {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 400, "message": "no file part"})
		return
	}
	writeJSON(w, http.StatusOK, []map[string]any{{"name": path.Base(target), "type": "file", "path": target}})
}

// writeFile writes r to the file at host, creating its parent directories.
func writeFile(host string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(host), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(host, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}

// stream writes the events of one process as a Connect stream.
type stream struct {
	mu sync.Mutex
	w  http.ResponseWriter
	rc *http.ResponseController
}

func (st *stream) send(flags byte, v any) {
	payload, _ := json.Marshal(v)
	head := make([]byte, 5)
	head[0] = flags
	binary.BigEndian.PutUint32(head[1:], uint32(len(payload)))
	st.mu.Lock()
	defer st.mu.Unlock()
	// A client that went away does not stop the process.
	_, _ = st.w.Write(append(head, payload...))
	_ = st.rc.Flush()
}

func (st *stream) event(kind string, v any) {
	st.send(0, map[string]any{"event": map[string]any{kind: v}})
}

// outputWriter turns what a process writes into data events.
type outputWriter struct {
	st   *stream
	name string
}

func (o outputWriter) Write(p []byte) (int, error) {
	// Bytes are base64 in proto3 JSON, which is how Go encodes a []byte.
	o.st.event("data", map[string]any{o.name: p})
	return len(p), nil
}

func (s *Service) start(w http.ResponseWriter, r *http.Request, b *box) {
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) < 5 || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/connect+json") {
		connectError(w, http.StatusUnsupportedMediaType, "invalid_argument", "a Connect stream with JSON messages is expected")
		return
	}
	var req struct {
		Process struct {
			Cmd  string            `json:"cmd"`
			Args []string          `json:"args"`
			Envs map[string]string `json:"envs"`
			Cwd  string            `json:"cwd"`
		} `json:"process"`
	}
	if n := binary.BigEndian.Uint32(raw[1:5]); int(n) != len(raw)-5 || json.Unmarshal(raw[5:], &req) != nil {
		connectError(w, http.StatusBadRequest, "invalid_argument", "malformed start request")
		return
	}
	st := &stream{w: w, rc: http.NewResponseController(w)}
	w.Header().Set("Content-Type", "application/connect+json")
	w.WriteHeader(http.StatusOK)
	// A streaming call reports an error as the last message of a 200.
	fail := func(code, format string, args ...any) {
		st.send(0x02, map[string]any{"error": map[string]any{"code": code, "message": fmt.Sprintf(format, args...)}})
	}

	dir := b.hostPath(req.Process.Cwd)
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		fail("invalid_argument", "cwd '%s' does not exist", req.Process.Cwd)
		return
	}
	// envd runs every command through /bin/sh, so a command that does not
	// exist is the shell's exit code 127.
	argv := []string{"-c", `exec "$@"`, "--", s.mapValue(b, req.Process.Cmd)}
	for _, a := range req.Process.Args {
		argv = append(argv, s.mapValue(b, a))
	}
	cmd := exec.Command("/bin/sh", argv...)
	cmd.Dir = dir
	env := map[string]string{
		"PATH":   os.Getenv("PATH"),
		"HOME":   b.hostPath("/home/user"),
		"USER":   "user",
		"TMPDIR": b.hostPath("/tmp"),
	}
	// The sandbox's variables, then the request's.
	for _, src := range []map[string]string{b.EnvVars, req.Process.Envs} {
		for k, v := range src {
			env[k] = s.mapValue(b, v)
		}
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	slices.Sort(cmd.Env)
	cmd.Stdout, cmd.Stderr = outputWriter{st, "stdout"}, outputWriter{st, "stderr"}
	ownProcessGroup(cmd)
	// A child that outlives the command may hold its pipes.
	cmd.WaitDelay = 2 * time.Second

	s.mu.Lock()
	if _, ok := s.boxes[b.ID]; !ok {
		s.mu.Unlock()
		fail("unavailable", "the sandbox is gone")
		return
	}
	if err := cmd.Start(); err != nil {
		s.mu.Unlock()
		fail("internal", "error starting process: %s", err)
		return
	}
	pid := uint32(cmd.Process.Pid)
	b.procs[pid] = cmd
	s.mu.Unlock()

	st.event("start", map[string]any{"pid": pid})
	_ = cmd.Wait()
	s.mu.Lock()
	delete(b.procs, pid)
	s.mu.Unlock()

	// Proto3 JSON leaves out a field with its zero value.
	end := map[string]any{"status": cmd.ProcessState.String()}
	if code := cmd.ProcessState.ExitCode(); code != 0 {
		end["exitCode"] = code
	}
	if cmd.ProcessState.Exited() {
		end["exited"] = true
	}
	st.event("end", end)
	st.send(0x02, map[string]any{})
}

func (s *Service) signal(w http.ResponseWriter, r *http.Request, b *box) {
	var req struct {
		Process struct {
			PID uint32 `json:"pid"`
		} `json:"process"`
		Signal string `json:"signal"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		connectError(w, http.StatusBadRequest, "invalid_argument", "malformed signal request")
		return
	}
	if req.Signal != "SIGNAL_SIGKILL" && req.Signal != "SIGNAL_SIGTERM" {
		connectError(w, http.StatusNotImplemented, "unimplemented", "invalid signal: %s", req.Signal)
		return
	}
	s.mu.Lock()
	cmd := b.procs[req.Process.PID]
	s.mu.Unlock()
	if cmd == nil {
		connectError(w, http.StatusNotFound, "not_found", "process with pid %d not found", req.Process.PID)
		return
	}
	if s.opts.SignalOneProcess {
		_ = cmd.Process.Kill()
	} else {
		killGroup(cmd)
	}
	writeJSON(w, http.StatusOK, map[string]any{})
}

// WaitGone waits until the sandbox is no longer running.
func (s *Service) WaitGone(ctx context.Context, id string) error {
	for {
		if _, ok := s.Sandbox(id); !ok {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}
