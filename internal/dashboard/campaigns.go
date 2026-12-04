package dashboard

import (
	"net/http"

	"github.com/xavidop/kojo/internal/core"
	"github.com/xavidop/kojo/internal/store"
)

// Campaigns: one task run as one session per repository (core/campaigns.go).
// The engine audits every change it makes to one.

// newCampaign is the body of POST /campaigns.
type newCampaign struct {
	Title       string            `json:"title"`
	Task        string            `json:"task"`
	Skill       string            `json:"skill"`
	Inputs      map[string]string `json:"inputs"`
	Repos       []string          `json:"repos"`
	Team        string            `json:"team"`
	Match       string            `json:"match"`
	MaxParallel *int              `json:"max_parallel"`
	Pilot       *int              `json:"pilot"`
}

// campaignActor is who is asking, as the actor a campaign records. Only
// operators reach the endpoints that change campaigns.
func campaignActor(r *http.Request) store.Actor {
	id := identity(r)
	return store.Actor{ID: id.Actor(), Name: id.Name, Email: id.Email, Trusted: true}
}

func (s *Server) createCampaign(w http.ResponseWriter, r *http.Request) {
	var in newCampaign
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	c, err := s.d.Engine.CreateCampaign(r.Context(), core.CampaignSpec{Title: in.Title, Task: in.Task, Skill: in.Skill,
		Inputs: in.Inputs, Repos: in.Repos, Team: in.Team, Match: in.Match, MaxParallel: in.MaxParallel, Pilot: in.Pilot}, campaignActor(r))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

func (s *Server) listCampaigns(w http.ResponseWriter, r *http.Request) {
	list, err := s.d.Engine.Campaigns(r.Context(), store.CampaignFilter{Status: r.URL.Query().Get("status"), Limit: intParam(r, "limit", 50)})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"campaigns": list})
}

func (s *Server) getCampaign(w http.ResponseWriter, r *http.Request) {
	v, err := s.d.Engine.CampaignView(r.Context(), r.PathValue("id"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, v)
}

// costBody is the body of confirm and continue: the cost bound the person
// agrees to.
type costBody struct {
	MaxCostUSD float64 `json:"max_cost_usd"`
}

func (s *Server) confirmCampaign(w http.ResponseWriter, r *http.Request) {
	var in costBody
	if err := decode(r, &in); err != nil {
		s.fail(w, r, err)
		return
	}
	if in.MaxCostUSD <= 0 {
		s.fail(w, r, bad("max_cost_usd is required: the cost bound you agree to, as the campaign's estimate reports it"))
		return
	}
	s.campaignAnswer(w, r)(s.d.Engine.ConfirmCampaign(r.Context(), r.PathValue("id"), in.MaxCostUSD, campaignActor(r)))
}

func (s *Server) continueCampaign(w http.ResponseWriter, r *http.Request) {
	var in costBody
	if r.ContentLength != 0 {
		if err := decode(r, &in); err != nil {
			s.fail(w, r, err)
			return
		}
	}
	s.campaignAnswer(w, r)(s.d.Engine.ContinueCampaign(r.Context(), r.PathValue("id"), in.MaxCostUSD, campaignActor(r)))
}

func (s *Server) cancelCampaign(w http.ResponseWriter, r *http.Request) {
	s.campaignAnswer(w, r)(s.d.Engine.CancelCampaign(r.Context(), r.PathValue("id"), campaignActor(r)))
}

func (s *Server) retryCampaign(w http.ResponseWriter, r *http.Request) {
	s.campaignAnswer(w, r)(s.d.Engine.RetryCampaign(r.Context(), r.PathValue("id"), campaignActor(r)))
}

// campaignAnswer writes the campaign an operation left, or its error.
func (s *Server) campaignAnswer(w http.ResponseWriter, r *http.Request) func(*store.Campaign, error) {
	return func(c *store.Campaign, err error) {
		if err != nil {
			s.fail(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, c)
	}
}
