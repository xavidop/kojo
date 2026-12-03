package proxy

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// ErrNoAdminToken is returned when the admin API is asked for without an
// admin token. The API hands out and replaces credentials, so it never runs
// open.
var ErrNoAdminToken = errors.New("proxy: the admin API needs an admin token")

// maxPolicyBytes bounds the body of a policy request.
const maxPolicyBytes = 1 << 20

// InstanceHeader is set on every authenticated admin API answer to the
// proxy's Instance, so a client notices a restart on any call.
const InstanceHeader = "Kojo-Proxy-Instance"

// ReadyBody and NotReadyBody are the bodies of GET /readyz on the admin
// listener.
const (
	ReadyBody    = "kojo-proxy ready\n"
	NotReadyBody = "kojo-proxy is waiting for a kōjō server to send it the sandbox policies\n"
)

// AdminHandler returns the admin API a remote core drives the proxy with:
//
//	PUT    /v1/policies/{sandboxID}   body: Policy (JSON); 204
//	PUT    /v1/policies/{sandboxID}?set_at=<RFC 3339 time>
//	                                  the same, recording when the client
//	                                  set it, for later restores
//	PUT    /v1/policies/{sandboxID}?restore=<RFC 3339 time>
//	                                  Restore; 204, or 409 when a newer
//	                                  policy is held
//	DELETE /v1/policies/{sandboxID}   204, also for an unknown sandbox
//	GET    /v1/endpoint               200, Endpoint (JSON)
//	GET    /v1/instance               200, {"instance": "<Instance>"}
//	GET    /v1/status                 200, Status (JSON)
//	POST   /v1/synced                 body: {"instance": "<Instance>"};
//	                                  MarkSynced; 204, or 409 for another
//	                                  instance
//	GET    /healthz                   200, no authentication
//	GET    /readyz                    200 when Ready, else 503; no
//	                                  authentication
//
// Every route except /healthz and /readyz needs "Authorization: Bearer
// <AdminToken>", and every answer to an authenticated request carries
// InstanceHeader. Policies carry real credentials: serve this handler on a
// network only the core reaches. It returns ErrNoAdminToken when
// Options.AdminToken is empty.
func (s *Server) AdminHandler() (http.Handler, error) {
	if s.opts.AdminToken == "" {
		return nil, ErrNoAdminToken
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, HealthBody)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		if !s.Ready() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, NotReadyBody)
			return
		}
		_, _ = io.WriteString(w, ReadyBody)
	})
	mux.Handle("PUT /v1/policies/{sandboxID}", s.adminAuth(s.adminSetPolicy))
	mux.Handle("DELETE /v1/policies/{sandboxID}", s.adminAuth(s.adminDeletePolicy))
	mux.Handle("GET /v1/endpoint", s.adminAuth(s.adminEndpoint))
	mux.Handle("GET /v1/instance", s.adminAuth(s.adminInstance))
	mux.Handle("GET /v1/status", s.adminAuth(s.adminStatus))
	mux.Handle("POST /v1/synced", s.adminAuth(s.adminSynced))
	return mux, nil
}

func (s *Server) adminAuth(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") || !sameSecret(s.opts.AdminToken, strings.TrimSpace(token)) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="kojo-proxy admin"`)
			adminError(w, http.StatusUnauthorized, "missing or wrong admin token")
			return
		}
		w.Header().Set(InstanceHeader, s.instance)
		next(w, r)
	})
}

// instanceBody is the JSON body of GET /v1/instance.
type instanceBody struct {
	Instance string `json:"instance"`
}

func (s *Server) adminInstance(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(instanceBody{Instance: s.instance})
}

func (s *Server) adminStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(s.Status())
}

func (s *Server) adminSynced(w http.ResponseWriter, r *http.Request) {
	var body instanceBody
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Instance == "" {
		adminError(w, http.StatusBadRequest, `the body must be {"instance": "<the instance the policies were sent to>"}`)
		return
	}
	if err := s.MarkSynced(body.Instance); err != nil {
		adminError(w, http.StatusConflict, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// adminTime parses the time of a set_at or restore query parameter.
func adminTime(raw string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil || t.IsZero() {
		return time.Time{}, errors.New("must be the RFC 3339 time the policy was set")
	}
	return t, nil
}

func (s *Server) adminSetPolicy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("sandboxID")
	var p Policy
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPolicyBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		adminError(w, http.StatusBadRequest, "invalid policy JSON: "+err.Error())
		return
	}
	if p.SandboxID == "" {
		p.SandboxID = id
	}
	if p.SandboxID != id {
		adminError(w, http.StatusBadRequest, "sandbox_id in the body does not match the URL")
		return
	}
	q := r.URL.Query()
	if q.Has("restore") {
		setAt, err := adminTime(q.Get("restore"))
		if err != nil {
			adminError(w, http.StatusBadRequest, "restore "+err.Error())
			return
		}
		applied, err := s.Restore(r.Context(), p, setAt)
		if err != nil {
			adminError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !applied {
			adminError(w, http.StatusConflict, "the proxy holds a newer policy for this sandbox")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var setAt time.Time
	if q.Has("set_at") {
		var err error
		if setAt, err = adminTime(q.Get("set_at")); err != nil {
			adminError(w, http.StatusBadRequest, "set_at "+err.Error())
			return
		}
	}
	if err := s.setAt(p, setAt); err != nil {
		adminError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminDeletePolicy(w http.ResponseWriter, r *http.Request) {
	if err := s.Delete(r.Context(), r.PathValue("sandboxID")); err != nil {
		adminError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) adminEndpoint(w http.ResponseWriter, r *http.Request) {
	ep, err := s.Endpoint(r.Context())
	if err != nil {
		adminError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(ep)
}

// adminErrorBody is the JSON body of an admin API error.
type adminErrorBody struct {
	Error string `json:"error"`
}

func adminError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(adminErrorBody{Error: msg})
}
