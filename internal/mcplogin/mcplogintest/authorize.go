package mcplogintest

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"html"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

// The authorization endpoint: a GET checks the authorization request and
// shows the sign-in page; the page's form posts back the person's choice,
// which redirects the browser to the client's redirect address. Approve and
// Deny play that person.

const (
	// signInTTL is how long a sign-in page can be answered.
	signInTTL = 10 * time.Minute
	// maxDocument bounds a client ID metadata document.
	maxDocument = 64 << 10
	// maxPage bounds a page Approve reads.
	maxPage = 1 << 20
	// The two buttons of the sign-in page.
	approveLabel = "Sign in as " + Account
	denyLabel    = "Deny"
)

// pendingSignIn is an authorization request the fake checked and showed a
// page for, waiting for the person's choice.
type pendingSignIn struct {
	client            *client
	redirect, state   string
	challenge, method string
	scope             []string
	expires           time.Time
}

func (s *Server) serveAuthorize(w http.ResponseWriter, r *http.Request, form url.Values) {
	switch r.Method {
	case http.MethodGet:
		s.authorizeRequest(w, r)
	case http.MethodPost:
		s.decide(w, form)
	default:
		methodNotAllowed(w, "GET, POST")
	}
}

// authorizeRequest checks an authorization request. A client or a redirect
// address it cannot trust gets an error page, never a redirect (RFC 6749
// §4.1.2.1); any other refusal goes back to the client's redirect address
// with error and state.
func (s *Server) authorizeRequest(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if p := repeated(q); p != "" {
		// Which of two client_id or redirect_uri values to trust is not
		// known, so this is a page, not a redirect.
		s.render(w, http.StatusBadRequest, page{Error: "invalid_request: the parameter " + p + " is repeated"})
		return
	}
	redirect := q.Get("redirect_uri")
	c, oerr := s.authorizeClient(r.Context(), q.Get("client_id"), redirect)
	if oerr != nil {
		s.render(w, http.StatusBadRequest, page{Error: oerr.code + ": " + oerr.desc})
		return
	}
	state := q.Get("state")
	method := q.Get("code_challenge_method")
	if method == "" {
		method = "plain" // RFC 7636 §4.3
	}
	scope := strings.Fields(q.Get("scope"))
	switch {
	case q.Get("response_type") != "code":
		oerr = &oauthError{code: "unsupported_response_type", desc: "response_type must be code"}
	case !c.may("authorization_code"):
		oerr = &oauthError{code: "unauthorized_client", desc: "this client did not register the authorization_code grant"}
	case q.Get("code_challenge") == "":
		oerr = invalidRequest("code_challenge is required")
	case method != s.pkceMethod():
		oerr = invalidRequest("code_challenge_method " + method + " is not supported")
	case !pkceValue(q.Get("code_challenge")):
		oerr = invalidRequest("code_challenge is malformed")
	default:
		if oerr = s.checkResource(q); oerr == nil {
			oerr = s.checkScopes(scope)
		}
	}
	if oerr != nil {
		s.redirectBack(w, redirect, http.StatusFound, state,
			url.Values{"error": {oerr.code}, "error_description": {oerr.desc}})
		return
	}
	now := time.Now()
	id := "req-" + rand.Text()
	s.mu.Lock()
	for k, p := range s.pending {
		if !now.Before(p.expires) {
			delete(s.pending, k)
		}
	}
	s.pending[id] = &pendingSignIn{
		client: c, redirect: redirect, state: state,
		challenge: q.Get("code_challenge"), method: method, scope: scope,
		expires: now.Add(signInTTL),
	}
	s.mu.Unlock()
	s.render(w, http.StatusOK, page{
		Client:   cmp.Or(c.name, c.id),
		Resource: s.URL,
		Scope:    strings.Join(scope, " "),
		Action:   s.issuerPath + "/authorize",
		Request:  id,
		Approve:  approveLabel,
		Deny:     denyLabel,
	})
}

// authorizeClient finds the client of an authorization request and checks
// its redirect address. A client ID metadata document is fetched again at
// every request.
func (s *Server) authorizeClient(ctx context.Context, id, redirect string) (*client, *oauthError) {
	switch {
	case id == "":
		return nil, invalidRequest("client_id is missing")
	case redirect == "":
		return nil, invalidRequest("redirect_uri is missing")
	case !redirectAddress(redirect):
		return nil, invalidRequest("redirect_uri is not an absolute address without a fragment")
	}
	s.mu.Lock()
	c := s.clients[id]
	s.mu.Unlock()
	if c == nil || c.document {
		if !s.o.ClientDocuments || !documentAddress(id) {
			return nil, &oauthError{code: "invalid_client", desc: "unknown client"}
		}
		var oerr *oauthError
		if c, oerr = s.fetchDocument(ctx, id); oerr != nil {
			return nil, oerr
		}
	}
	if !c.allows(redirect) {
		return nil, invalidRequest("redirect_uri is not one the client registered")
	}
	return c, nil
}

// documentAddress is a client ID that names a client ID metadata document:
// https, a host, a path, no user and no fragment.
func documentAddress(id string) bool {
	u, err := url.Parse(id)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil &&
		u.Path != "" && u.Path != "/" && !strings.Contains(id, "#")
}

// fetchDocument reads a client ID metadata document through
// Options.DocumentClient. The document must name itself as client_id, list
// redirect addresses, and have no secret. Its grant_types default to
// authorization_code alone (RFC 7591 §2), and may add refresh_token only.
func (s *Server) fetchDocument(ctx context.Context, id string) (*client, *oauthError) {
	refuse := func(desc string) (*client, *oauthError) {
		return nil, &oauthError{code: "invalid_client", desc: desc}
	}
	if s.o.DocumentClient == nil {
		return refuse("this server fetches no client ID metadata document")
	}
	s.mu.Lock()
	s.counts.Document++
	s.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return refuse("the client ID is not an address")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.o.DocumentClient.Do(req)
	if err != nil {
		return refuse("the client ID metadata document could not be fetched")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return refuse(fmt.Sprintf("the client ID metadata document answered %d", resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil || len(body) > maxDocument {
		return refuse("the client ID metadata document could not be read whole")
	}
	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
		GrantTypes              []string `json:"grant_types"`
	}
	public := func(g string) bool { return g == "authorization_code" || g == "refresh_token" }
	switch {
	case json.Unmarshal(body, &doc) != nil:
		return refuse("the client ID metadata document is not a JSON object")
	case doc.ClientID != id:
		return refuse("the client ID metadata document's client_id is not its own address")
	case len(doc.RedirectURIs) == 0:
		return refuse("the client ID metadata document lists no redirect_uris")
	case doc.TokenEndpointAuthMethod != "" && doc.TokenEndpointAuthMethod != "none":
		return refuse("a client ID metadata document's client has no secret: token_endpoint_auth_method must be none")
	case slices.ContainsFunc(doc.GrantTypes, func(g string) bool { return !public(g) }):
		return refuse("a client ID metadata document's client has no secret: grant_types may hold authorization_code and refresh_token only")
	}
	grants := doc.GrantTypes
	if len(grants) == 0 {
		grants = []string{"authorization_code"}
	}
	c := &client{
		id: id, name: doc.ClientName, redirects: append([]string{}, doc.RedirectURIs...),
		method: "none", grants: slices.Clone(grants), document: true,
	}
	s.mu.Lock()
	s.clients[id] = c
	s.mu.Unlock()
	return c, nil
}

// decide takes the sign-in page's form: one of its buttons, and the hidden
// field naming the request. A request is answered once.
func (s *Server) decide(w http.ResponseWriter, form url.Values) {
	decision := form.Get("decision")
	if decision != "approve" && decision != "deny" {
		s.render(w, http.StatusBadRequest, page{Error: "invalid_request: the form names no decision"})
		return
	}
	id := form.Get("request")
	now := time.Now()
	var code string
	s.mu.Lock()
	p := s.pending[id]
	delete(s.pending, id)
	open := p != nil && now.Before(p.expires)
	if open && decision == "approve" {
		code = s.newSecret("code-")
		s.codes[code] = &authCode{
			client: p.client.id, redirect: p.redirect,
			challenge: p.challenge, method: p.method, scope: p.scope,
			expires: now.Add(codeTTL),
		}
	}
	s.mu.Unlock()
	if !open {
		s.render(w, http.StatusBadRequest, page{Error: "invalid_request: this sign-in is no longer open: start it again"})
		return
	}
	params := url.Values{"code": {code}}
	if decision == "deny" {
		params = url.Values{"error": {"access_denied"}, "error_description": {"the person denied access"}}
	}
	s.redirectBack(w, p.redirect, http.StatusSeeOther, p.state, params)
}

// redirectBack sends the browser to the client's redirect address with
// params, the state and, with SendsIss, iss (RFC 9207 §2).
func (s *Server) redirectBack(w http.ResponseWriter, redirect string, status int, state string, params url.Values) {
	u, err := url.Parse(redirect)
	if err != nil {
		s.render(w, http.StatusBadRequest, page{Error: "invalid_request: redirect_uri does not parse"})
		return
	}
	q := u.Query()
	for k, v := range params {
		q[k] = v
	}
	if state != "" {
		q.Set("state", state)
	}
	if s.o.SendsIss {
		q.Set("iss", s.Issuer)
	}
	u.RawQuery = q.Encode()
	w.Header().Set("Location", u.String())
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
}

// page is what the sign-in page shows: a form, or the reason of an error.
type page struct {
	Error                          string
	Client, Resource, Scope        string
	Action, Request, Approve, Deny string
}

// pageTemplate is the sign-in page: plain HTML with its style inline, no
// script and no other resource, so a browser driven by a test and a
// screenshot need nothing but the fake.
var pageTemplate = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{if .Error}}Sign-in refused{{else}}Sign in{{end}} · test provider</title>
<style>
body { margin: 0; background: #f4f4f2; color: #1b1f24; font: 16px/1.5 system-ui, sans-serif; }
main { max-width: 30rem; margin: 4rem auto; padding: 2rem; background: #fff; border: 1px solid #d9d9d4; border-radius: 8px; }
h1 { margin: 0 0 1rem; font-size: 1.25rem; }
code { overflow-wrap: anywhere; }
form { display: flex; gap: .75rem; margin-top: 1.5rem; }
button { padding: .5rem 1rem; border: 1px solid #1b1f24; border-radius: 6px; background: #fff; color: #1b1f24; font: inherit; cursor: pointer; }
button[value="approve"] { background: #1b1f24; color: #fff; }
</style>
</head>
<body>
<main>
{{- if .Error}}
<h1>Sign-in refused</h1>
<p id="error">{{.Error}}</p>
{{- else}}
<h1>Sign in to the test provider</h1>
<p><strong>{{.Client}}</strong> asks to use <code>{{.Resource}}</code> as you.</p>
{{- with .Scope}}
<p>Scopes: <code>{{.}}</code></p>
{{- end}}
<form method="post" action="{{.Action}}">
<input type="hidden" name="request" value="{{.Request}}">
<button type="submit" name="decision" value="approve">{{.Approve}}</button>
<button type="submit" name="decision" value="deny">{{.Deny}}</button>
</form>
{{- end}}
</main>
</body>
</html>
`))

func (s *Server) render(w http.ResponseWriter, status int, p page) {
	var b bytes.Buffer
	if err := pageTemplate.Execute(&b, p); err != nil {
		http.Error(w, "the page did not render", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	// No form-action: Chromium applies it to the redirect after the post,
	// which goes to the client.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b.Bytes())
}

// Approve plays the person at the sign-in page: it opens authorizeURL as a
// browser would and presses "Sign in as kojo-bot". It returns the address
// the fake then sends the browser to (the client's redirect address with
// code, state and, with SendsIss, iss) without following it. A request the
// fake refuses by redirecting (no PKCE, another resource, an unknown scope)
// comes back the same way, with error in place of code.
//
// The error is for a request the fake answers with an error page (an
// unknown client, a redirect address the client did not register, a client
// ID metadata document it refused) and for an address that is not the
// fake's authorization endpoint, which it does not request.
func (s *Server) Approve(ctx context.Context, authorizeURL string) (callback *url.URL, err error) {
	return s.press(ctx, authorizeURL, approveLabel)
}

// Deny is Approve pressing "Deny": the redirect address gets
// error=access_denied.
func (s *Server) Deny(ctx context.Context, authorizeURL string) (callback *url.URL, err error) {
	return s.press(ctx, authorizeURL, denyLabel)
}

var (
	formRE   = regexp.MustCompile(`<form method="post" action="([^"]*)">`)
	hiddenRE = regexp.MustCompile(`<input type="hidden" name="([^"]*)" value="([^"]*)">`)
	buttonRE = regexp.MustCompile(`<button type="submit" name="([^"]*)" value="([^"]*)">([^<]*)</button>`)
	errorRE  = regexp.MustCompile(`<p id="error">([^<]*)</p>`)
)

// press opens the page at authorizeURL and posts its form with the button
// labelled label, as a person's browser does.
func (s *Server) press(ctx context.Context, authorizeURL, label string) (*url.URL, error) {
	u, err := url.Parse(authorizeURL)
	if err != nil || !s.authorizeEndpoint(u) {
		return nil, fmt.Errorf("mcplogintest: not this fake's authorization endpoint (%s%s/authorize)", s.issuerOrigin, s.issuerPath)
	}
	status, header, body, err := s.browse(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if redirected(status) {
		return location(u, header)
	}
	if status != http.StatusOK {
		return nil, pageError(status, body)
	}
	form, action, err := pageForm(body, label)
	if err != nil {
		return nil, err
	}
	target, err := u.Parse(action)
	if err != nil || !s.authorizeEndpoint(target) {
		return nil, fmt.Errorf("mcplogintest: the sign-in page posts elsewhere (%q)", action)
	}
	status, header, body, err = s.browse(ctx, http.MethodPost, target.String(), form)
	if err != nil {
		return nil, err
	}
	if !redirected(status) {
		return nil, pageError(status, body)
	}
	return location(target, header)
}

func (s *Server) authorizeEndpoint(u *url.URL) bool {
	return u.Scheme+"://"+u.Host == s.issuerOrigin && u.Path == s.issuerPath+"/authorize"
}

// browse sends one request as the person's browser, following no redirect.
func (s *Server) browse(ctx context.Context, method, target string, form url.Values) (int, http.Header, string, error) {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return 0, nil, "", fmt.Errorf("mcplogintest: %w", err)
	}
	req.Header.Set("Accept", "text/html")
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := s.person.Do(req)
	if err != nil {
		return 0, nil, "", fmt.Errorf("mcplogintest: the authorization endpoint: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxPage))
	if err != nil {
		return 0, nil, "", fmt.Errorf("mcplogintest: the authorization endpoint's answer: %w", err)
	}
	return resp.StatusCode, resp.Header, string(b), nil
}

func redirected(status int) bool {
	switch status {
	case http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect:
		return true
	}
	return false
}

func location(base *url.URL, header http.Header) (*url.URL, error) {
	u, err := base.Parse(header.Get("Location"))
	if err != nil || header.Get("Location") == "" {
		return nil, fmt.Errorf("mcplogintest: a redirect without a usable Location")
	}
	return u, nil
}

// pageForm reads the sign-in page's form: its action, its hidden fields and
// the button labelled label.
func pageForm(body, label string) (url.Values, string, error) {
	action := formRE.FindStringSubmatch(body)
	if action == nil {
		return nil, "", fmt.Errorf("mcplogintest: the sign-in page has no form")
	}
	form := url.Values{}
	for _, m := range hiddenRE.FindAllStringSubmatch(body, -1) {
		form.Add(html.UnescapeString(m[1]), html.UnescapeString(m[2]))
	}
	for _, m := range buttonRE.FindAllStringSubmatch(body, -1) {
		if html.UnescapeString(m[3]) == label {
			form.Set(html.UnescapeString(m[1]), html.UnescapeString(m[2]))
			return form, html.UnescapeString(action[1]), nil
		}
	}
	return nil, "", fmt.Errorf("mcplogintest: the sign-in page has no button %q", label)
}

func pageError(status int, body string) error {
	reason := "no reason given"
	if m := errorRE.FindStringSubmatch(body); m != nil {
		reason = html.UnescapeString(m[1])
	}
	return fmt.Errorf("mcplogintest: the authorization endpoint answered %d: %s", status, reason)
}
