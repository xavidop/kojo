package asana

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/tracker"
)

// task is GET /tasks/{task_gid} with the fields kōjō asks for.
type task struct {
	GID          string `json:"gid"`
	Name         string `json:"name"`
	Notes        string `json:"notes"`
	PermalinkURL string `json:"permalink_url"`
	Projects     []struct {
		GID string `json:"gid"`
	} `json:"projects"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Memberships []struct {
		Project struct {
			GID string `json:"gid"`
		} `json:"project"`
		Section *struct {
			GID  string `json:"gid"`
			Name string `json:"name"`
		} `json:"section"`
	} `json:"memberships"`
}

func (t *Tracker) task(ctx context.Context, gid string) (*task, error) {
	var tk task
	err := call(ctx, t.http, t.api, t.cfg.Token, http.MethodGet,
		"/tasks/"+url.PathEscape(gid)+"?opt_fields=name,notes,permalink_url,projects,tags.name,memberships.project,memberships.section.name", nil, &tk)
	if err != nil {
		return nil, err
	}
	return &tk, nil
}

// GetTicket implements tracker.Tracker: the task and its comments.
func (t *Tracker) GetTicket(ctx context.Context, id string) (*tracker.Ticket, error) {
	tk, err := t.task(ctx, id)
	if err != nil {
		return nil, err
	}
	out := &tracker.Ticket{Tracker: t.Name(), ID: tk.GID, URL: tk.PermalinkURL, Title: tk.Name, Description: tk.Notes}
	for _, p := range tk.Projects {
		out.Projects = append(out.Projects, p.GID)
	}
	for _, tag := range tk.Tags {
		out.Labels = append(out.Labels, tag.Name)
	}
	if len(tk.Memberships) > 0 && tk.Memberships[0].Section != nil {
		out.Status = tk.Memberships[0].Section.Name
	}
	var stories []struct {
		GID       string    `json:"gid"`
		Text      string    `json:"text"`
		CreatedAt time.Time `json:"created_at"`
		CreatedBy *user     `json:"created_by"`
	}
	err = call(ctx, t.http, t.api, t.cfg.Token, http.MethodGet,
		"/tasks/"+url.PathEscape(id)+"/stories?resource_subtype=comment_added&sort_ascending=false&limit=50&opt_fields=text,created_at,created_by.name", nil, &stories)
	if err != nil {
		return nil, err
	}
	// The newest 50 were asked for; they are kept oldest first.
	for _, s := range stories {
		out.Comments = append(out.Comments, tracker.Comment{ID: s.GID, Author: t.person(s.CreatedBy), Body: s.Text, CreatedAt: s.CreatedAt})
	}
	sort.SliceStable(out.Comments, func(i, j int) bool { return out.Comments[i].CreatedAt.Before(out.Comments[j].CreatedAt) })
	return out, nil
}

// Comment implements tracker.Tracker. The comment is posted as plain text:
// Asana's rich text accepts only a few tags, and refuses the whole comment
// for one it does not know.
func (t *Tracker) Comment(ctx context.Context, id, text string) (string, error) {
	return "", call(ctx, t.http, t.api, t.cfg.Token, http.MethodPost, "/tasks/"+url.PathEscape(id)+"/stories", map[string]any{"text": text}, nil)
}

// Move implements tracker.Tracker: the task moves to the section of the
// configured name, in the first of its projects that has one.
func (t *Tracker) Move(ctx context.Context, id string, stage tracker.Stage) error {
	name := t.status(stage)
	if name == "" {
		return nil
	}
	tk, err := t.task(ctx, id)
	if err != nil {
		return err
	}
	for _, m := range tk.Memberships {
		if m.Section != nil && strings.EqualFold(m.Section.Name, name) {
			return nil
		}
	}
	for _, m := range tk.Memberships {
		var sections []struct {
			GID  string `json:"gid"`
			Name string `json:"name"`
		}
		if err := call(ctx, t.http, t.api, t.cfg.Token, http.MethodGet, "/projects/"+url.PathEscape(m.Project.GID)+"/sections?opt_fields=name", nil, &sections); err != nil {
			if errors.Is(err, tracker.ErrNotFound) {
				continue
			}
			return err
		}
		for _, s := range sections {
			if strings.EqualFold(s.Name, name) {
				return call(ctx, t.http, t.api, t.cfg.Token, http.MethodPost, "/sections/"+url.PathEscape(s.GID)+"/addTask", map[string]any{"task": tk.GID}, nil)
			}
		}
	}
	return fmt.Errorf("asana: none of the task's projects has a section named %q", name)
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
