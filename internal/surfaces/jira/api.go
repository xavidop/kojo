package jira

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// issue is GET /rest/api/3/issue/{issueIdOrKey} with the fields kōjō asks
// for. Description and comment bodies are ADF.
type issue struct {
	ID     string `json:"id"`
	Key    string `json:"key"`
	Fields struct {
		Summary     string   `json:"summary"`
		Description richText `json:"description"`
		Labels      []string `json:"labels"`
		Project     struct {
			Key string `json:"key"`
		} `json:"project"`
		Status struct {
			Name string `json:"name"`
		} `json:"status"`
	} `json:"fields"`
}

// comments is GET /rest/api/3/issue/{issueIdOrKey}/comment.
type comments struct {
	Comments []struct {
		ID      string   `json:"id"`
		Author  *account `json:"author"`
		Body    richText `json:"body"`
		Created string   `json:"created"`
	} `json:"comments"`
}

// jiraTime is the format of Jira's timestamps (2009-12-16T23:46:10.612-0600).
const jiraTime = "2006-01-02T15:04:05.000-0700"

// GetTicket implements tracker.Tracker. id is the issue's ID or key.
func (t *Tracker) GetTicket(ctx context.Context, id string) (*tracker.Ticket, error) {
	var is issue
	path := "/rest/api/3/issue/" + url.PathEscape(id) + "?fields=summary,description,labels,project,status"
	if err := t.do(ctx, http.MethodGet, path, nil, &is); err != nil {
		return nil, err
	}
	// The newest 50 comments; they are kept oldest first.
	var cs comments
	if err := t.do(ctx, http.MethodGet, "/rest/api/3/issue/"+url.PathEscape(is.ID)+"/comment?orderBy=-created&maxResults=50", nil, &cs); err != nil {
		return nil, err
	}
	tk := &tracker.Ticket{Tracker: t.Name(), ID: is.ID, Key: is.Key, URL: t.browse(is.Key), Title: is.Fields.Summary,
		Description: is.Fields.Description.String(), Labels: is.Fields.Labels, Status: is.Fields.Status.Name}
	if k := is.Fields.Project.Key; k != "" {
		tk.Projects = []string{k}
	}
	for _, c := range cs.Comments {
		at, _ := time.Parse(jiraTime, c.Created)
		tk.Comments = append(tk.Comments, tracker.Comment{ID: c.ID, Author: t.person(c.Author), Body: c.Body.String(), CreatedAt: at})
	}
	sort.SliceStable(tk.Comments, func(i, j int) bool { return tk.Comments[i].CreatedAt.Before(tk.Comments[j].CreatedAt) })
	return tk, nil
}

// Comment implements tracker.Tracker: the Markdown is posted as an ADF
// document. Jira's answer has no address of the comment in the web UI.
func (t *Tracker) Comment(ctx context.Context, id, text string) (string, error) {
	return "", t.do(ctx, http.MethodPost, "/rest/api/3/issue/"+url.PathEscape(id)+"/comment", map[string]any{"body": toADF(text)}, nil)
}

// Move implements tracker.Tracker: the issue takes the transition that
// leads to the status of the configured name.
func (t *Tracker) Move(ctx context.Context, id string, stage tracker.Stage) error {
	name := t.status(stage)
	if name == "" {
		return nil
	}
	var cur issue
	if err := t.do(ctx, http.MethodGet, "/rest/api/3/issue/"+url.PathEscape(id)+"?fields=status", nil, &cur); err != nil {
		return err
	}
	if strings.EqualFold(cur.Fields.Status.Name, name) {
		return nil
	}
	var trs struct {
		Transitions []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			To   struct {
				Name string `json:"name"`
			} `json:"to"`
		} `json:"transitions"`
	}
	if err := t.do(ctx, http.MethodGet, "/rest/api/3/issue/"+url.PathEscape(id)+"/transitions", nil, &trs); err != nil {
		return err
	}
	for _, tr := range trs.Transitions {
		if strings.EqualFold(tr.To.Name, name) {
			return t.do(ctx, http.MethodPost, "/rest/api/3/issue/"+url.PathEscape(id)+"/transitions",
				map[string]any{"transition": map[string]string{"id": tr.ID}}, nil)
		}
	}
	return fmt.Errorf("jira: no transition of issue %s leads to the status %q (or kōjō's account may not transition it)", id, name)
}

func (t *Tracker) status(stage tracker.Stage) string {
	switch stage {
	case tracker.StageStarted:
		return t.cfg.Status.Started
	case tracker.StageReview:
		return t.cfg.Status.Review
	}
	return ""
}
