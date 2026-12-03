package linear

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

const issueQuery = `query Issue($id: String!) {
  issue(id: $id) {
    id identifier title description url
    team { id key }
    project { id name }
    labels(first: 50) { nodes { name } }
    state { name }
    comments(first: 50) { nodes { id body createdAt user { id name email } } }
  }
}`

type issue struct {
	ID          string `json:"id"`
	Identifier  string `json:"identifier"`
	Title       string `json:"title"`
	Description string `json:"description"`
	URL         string `json:"url"`
	Team        struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	} `json:"team"`
	Project *struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"project"`
	Labels struct {
		Nodes []struct {
			Name string `json:"name"`
		} `json:"nodes"`
	} `json:"labels"`
	State struct {
		Name string `json:"name"`
	} `json:"state"`
	Comments struct {
		Nodes []struct {
			ID        string    `json:"id"`
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"createdAt"`
			User      *struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"user"`
		} `json:"nodes"`
	} `json:"comments"`
}

func (t *Tracker) issue(ctx context.Context, id string) (*issue, error) {
	var out struct {
		Issue *issue `json:"issue"`
	}
	if err := t.query(ctx, issueQuery, map[string]any{"id": id}, &out); err != nil {
		return nil, err
	}
	if out.Issue == nil {
		return nil, tracker.ErrNotFound
	}
	return out.Issue, nil
}

// GetTicket implements tracker.Tracker. id is the issue's UUID or its
// identifier (ENG-123): Linear's issue query takes either.
func (t *Tracker) GetTicket(ctx context.Context, id string) (*tracker.Ticket, error) {
	is, err := t.issue(ctx, id)
	if err != nil {
		return nil, err
	}
	tk := &tracker.Ticket{Tracker: t.Name(), ID: is.ID, Key: is.Identifier, URL: is.URL, Title: is.Title,
		Description: is.Description, Team: is.Team.Key, Status: is.State.Name}
	if p := is.Project; p != nil {
		tk.Projects = []string{p.Name, p.ID}
	}
	for _, l := range is.Labels.Nodes {
		tk.Labels = append(tk.Labels, l.Name)
	}
	for _, c := range is.Comments.Nodes {
		var who tracker.Person
		if u := c.User; u != nil {
			who = t.person(u.ID, u.Name, u.Email)
		}
		tk.Comments = append(tk.Comments, tracker.Comment{ID: c.ID, Author: who, Body: c.Body, CreatedAt: c.CreatedAt})
	}
	sort.SliceStable(tk.Comments, func(i, j int) bool { return tk.Comments[i].CreatedAt.Before(tk.Comments[j].CreatedAt) })
	return tk, nil
}

// Comment implements tracker.Tracker. Linear comments are Markdown, so the
// text is posted as it is.
func (t *Tracker) Comment(ctx context.Context, id, text string) (string, error) {
	var out struct {
		CommentCreate struct {
			Success bool `json:"success"`
			Comment struct {
				ID  string `json:"id"`
				URL string `json:"url"`
			} `json:"comment"`
		} `json:"commentCreate"`
	}
	err := t.query(ctx, `mutation Comment($issueId: String!, $body: String!) {
  commentCreate(input: { issueId: $issueId, body: $body }) { success comment { id url } }
}`, map[string]any{"issueId": id, "body": text}, &out)
	if err != nil {
		return "", err
	}
	if !out.CommentCreate.Success {
		return "", errors.New("linear: the comment was not created")
	}
	return out.CommentCreate.Comment.URL, nil
}

// Move implements tracker.Tracker: the issue moves to the workflow state of
// its team that has the configured name.
func (t *Tracker) Move(ctx context.Context, id string, stage tracker.Stage) error {
	name := t.status(stage)
	if name == "" {
		return nil
	}
	var cur struct {
		Issue *struct {
			ID    string `json:"id"`
			State struct {
				Name string `json:"name"`
			} `json:"state"`
			Team struct {
				ID string `json:"id"`
			} `json:"team"`
		} `json:"issue"`
	}
	if err := t.query(ctx, `query State($id: String!) { issue(id: $id) { id state { name } team { id } } }`, map[string]any{"id": id}, &cur); err != nil {
		return err
	}
	if cur.Issue == nil {
		return tracker.ErrNotFound
	}
	if strings.EqualFold(cur.Issue.State.Name, name) {
		return nil
	}
	var states struct {
		WorkflowStates struct {
			Nodes []struct {
				ID string `json:"id"`
			} `json:"nodes"`
		} `json:"workflowStates"`
	}
	err := t.query(ctx, `query States($teamId: ID!, $name: String!) {
  workflowStates(filter: { team: { id: { eq: $teamId } }, name: { eqIgnoreCase: $name } }) { nodes { id } }
}`, map[string]any{"teamId": cur.Issue.Team.ID, "name": name}, &states)
	if err != nil {
		return err
	}
	if len(states.WorkflowStates.Nodes) == 0 {
		return fmt.Errorf("linear: the issue's team has no workflow state named %q", name)
	}
	var upd struct {
		IssueUpdate struct {
			Success bool `json:"success"`
		} `json:"issueUpdate"`
	}
	err = t.query(ctx, `mutation Move($id: String!, $stateId: String!) {
  issueUpdate(id: $id, input: { stateId: $stateId }) { success }
}`, map[string]any{"id": cur.Issue.ID, "stateId": states.WorkflowStates.Nodes[0].ID}, &upd)
	if err != nil {
		return err
	}
	if !upd.IssueUpdate.Success {
		return fmt.Errorf("linear: the issue was not moved to %q", name)
	}
	return nil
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
