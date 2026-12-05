package datadog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/surfaces/alerts"
)

// Bounds of what one issue puts into an alert. The core cuts the text it
// makes from an alert further; these keep a large answer from being copied
// whole.
const (
	maxFrames  = 100
	maxContext = 10
	maxTitle   = 500
	maxLine    = 500
)

// sampleType is the type of a sample in the answer's included list
// (IssueSampleType).
const sampleType = "error_tracking_issue_sample"

// Sample biases kōjō asks for. Only the git_metadata sample has a parsed
// stack trace (IssueSampleErrorStack); latest is the fallback.
const (
	biasGitMetadata = "git_metadata"
	biasLatest      = "latest"
)

// issueResponse is what kōjō reads of "Get the details of an error tracking
// issue" (IssueResponse), GET /api/v2/error-tracking/issues/{issue_id}
// ?include=samples. Only these fields are decoded: a sample's RUM
// application, session, view, replay, trace, span, device and raw event are
// never read.
type issueResponse struct {
	Data struct {
		ID         string `json:"id"`
		Attributes struct {
			ErrorType       string `json:"error_type"`
			ErrorMessage    string `json:"error_message"`
			FilePath        string `json:"file_path"`
			FunctionName    string `json:"function_name"`
			Service         string `json:"service"`
			State           string `json:"state"`
			FirstSeen       int64  `json:"first_seen"`
			LastSeen        int64  `json:"last_seen"`
			LastSeenVersion string `json:"last_seen_version"`
		} `json:"attributes"`
	} `json:"data"`
	Included []json.RawMessage `json:"included"`
}

// sample is an included IssueSample.
type sample struct {
	Type       string `json:"type"`
	Attributes struct {
		Biases     []string    `json:"biases"`
		Timestamp  time.Time   `json:"timestamp"`
		ErrorStack *errorStack `json:"error_stack"`
		// Links locate frames in the repository by their index, where a
		// frame's own git_file_location is empty.
		Links []struct {
			FrameID      int             `json:"frame_id"`
			CodeLocation gitFileLocation `json:"code_location"`
		} `json:"links"`
	} `json:"attributes"`
}

type errorStack struct {
	// Frames are from the top of the stack: the frame that raised first.
	Frames []stackFrame `json:"frames"`
}

type stackFrame struct {
	Text            string          `json:"text"`
	GitFileLocation gitFileLocation `json:"git_file_location"`
	CodeSnippet     struct {
		Lines  []string `json:"lines"`
		Offset int      `json:"offset"`
	} `json:"code_snippet"`
}

type gitFileLocation struct {
	FilePath  string `json:"filepath"`
	FirstLine int    `json:"first_line"`
}

// Enrich implements alerts.Source: the issue's error type and message, its
// file and function, the version it was last seen in, its state, when it
// was first and last seen, and the stack trace of a sample. An issue of
// another service than the one the alert's scope named is ErrIgnored, so a
// monitor's scope cannot send one service's issue to another's repository.
func (s *Source) Enrich(ctx context.Context, a *alerts.Alert) error {
	if !issueIDRE.MatchString(a.IssueID) {
		return fmt.Errorf("datadog: issue ID %q is not an issue ID", a.IssueID)
	}
	q := url.Values{"include": {"samples"}, "filter[samples.biases]": {biasGitMetadata + "," + biasLatest}}
	var is issueResponse
	if err := s.call(ctx, http.MethodGet, "/api/v2/error-tracking/issues/"+url.PathEscape(a.IssueID), q, nil, true, &is); err != nil {
		var ae *apiError
		if errors.As(err, &ae) && ae.Status == http.StatusForbidden {
			return &apiError{Status: ae.Status, Path: ae.Path,
				Detail: "the application key needs the error_tracking_read permission and access to the issue's data"}
		}
		return err
	}
	if !strings.EqualFold(is.Data.ID, a.IssueID) {
		return fmt.Errorf("datadog: asked for issue %s, the answer is about %q: %w", a.IssueID, oneLine(is.Data.ID, 80), alerts.ErrOtherIssue)
	}
	at := is.Data.Attributes
	if !strings.EqualFold(at.Service, a.Project) {
		return fmt.Errorf("%w: issue %s belongs to service %q, not to %q, the service of the monitor's group", alerts.ErrIgnored,
			a.IssueID, oneLine(at.Service, 200), a.Project)
	}

	a.ShortID = shortID(a.IssueID)
	a.Title = oneLine(title(at.ErrorType, at.ErrorMessage), maxTitle)
	a.Culprit = oneLine(culprit(at.FunctionName, at.FilePath), maxLine)
	a.Release = oneLine(at.LastSeenVersion, maxLine)
	a.Status = status(at.State)
	if at.FirstSeen > 0 {
		a.FirstSeen = time.UnixMilli(at.FirstSeen).UTC()
	}
	if at.LastSeen > 0 {
		a.LastSeen = time.UnixMilli(at.LastSeen).UTC()
	}
	frames := framesOf(pickSample(is.Included))
	if at.ErrorType != "" || at.ErrorMessage != "" || len(frames) > 0 {
		a.Exceptions = []alerts.Exception{{Type: at.ErrorType, Value: at.ErrorMessage, Frames: frames}}
	}
	return nil
}

// shortID is the start of an issue's ID: Datadog has no short name.
func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func title(errType, msg string) string {
	switch {
	case errType != "" && msg != "":
		return errType + ": " + msg
	case msg != "":
		return msg
	}
	return errType
}

func culprit(function, file string) string {
	switch {
	case function != "" && file != "":
		return function + " in " + file
	case function != "":
		return function
	}
	return file
}

// status maps an issue's state (IssueState) to alerts' statuses. Every
// state but RESOLVED and IGNORED (OPEN, ACKNOWLEDGED, EXCLUDED) is
// unresolved.
func status(state string) string {
	switch strings.ToUpper(state) {
	case "RESOLVED":
		return alerts.StatusResolved
	case "IGNORED":
		return alerts.StatusIgnored
	}
	return alerts.StatusUnresolved
}

// pickSample returns the sample whose stack trace kōjō reads: the newest
// with frames, a git_metadata one before a latest one before any other.
// It returns nil when no sample has frames.
func pickSample(included []json.RawMessage) *sample {
	var list []sample
	for _, raw := range included {
		var sm sample
		if json.Unmarshal(raw, &sm) != nil || sm.Type != sampleType || sm.Attributes.ErrorStack == nil ||
			len(sm.Attributes.ErrorStack.Frames) == 0 {
			continue
		}
		list = append(list, sm)
	}
	rank := func(sm sample) int {
		for _, b := range sm.Attributes.Biases {
			if b == biasGitMetadata {
				return 0
			}
		}
		for _, b := range sm.Attributes.Biases {
			if b == biasLatest {
				return 1
			}
		}
		return 2
	}
	sort.SliceStable(list, func(i, j int) bool {
		if ri, rj := rank(list[i]), rank(list[j]); ri != rj {
			return ri < rj
		}
		return list[i].Attributes.Timestamp.After(list[j].Attributes.Timestamp)
	})
	if len(list) == 0 {
		return nil
	}
	return &list[0]
}

// framesOf turns a sample's stack into alerts' frames, oldest first as
// alerts.Exception wants them: Datadog lists them from the top of the
// stack, so the order is reversed. A frame with a location in the
// repository is the application's own, with its source lines; another is
// read from its text.
func framesOf(sm *sample) []alerts.Frame {
	if sm == nil {
		return nil
	}
	links := map[int]gitFileLocation{}
	for _, l := range sm.Attributes.Links {
		links[l.FrameID] = l.CodeLocation
	}
	stack := sm.Attributes.ErrorStack.Frames
	if len(stack) > maxFrames {
		// The frames that raised are the first ones.
		stack = stack[:maxFrames]
	}
	out := make([]alerts.Frame, 0, len(stack))
	for i := len(stack) - 1; i >= 0; i-- {
		f := stack[i]
		loc := f.GitFileLocation
		if loc.FilePath == "" {
			loc = links[i]
		}
		fr := alerts.Frame{ContextLine: -1}
		file, function, line := parseFrameText(f.Text)
		if loc.FilePath != "" {
			fr.File, fr.Line, fr.InApp = oneLine(loc.FilePath, maxLine), loc.FirstLine, true
			fr.Function = function
			fr.Context, fr.ContextLine = snippet(f.CodeSnippet.Lines, f.CodeSnippet.Offset, loc.FirstLine)
		} else {
			fr.File, fr.Function, fr.Line = file, function, line
			if file == "" && function == "" {
				fr.Function = oneLine(f.Text, maxLine)
			}
		}
		out = append(out, fr)
	}
	return out
}

// snippet cuts a frame's source lines to at most maxContext before and
// after its line, and returns the index of the line among them, or -1
// when they do not hold it.
func snippet(lines []string, offset, line int) ([]string, int) {
	if len(lines) == 0 {
		return nil, -1
	}
	at := line - offset
	if offset <= 0 || line <= 0 || at < 0 || at >= len(lines) {
		if len(lines) > 2*maxContext+1 {
			lines = lines[:2*maxContext+1]
		}
		return clipLines(lines), -1
	}
	from, to := max(0, at-maxContext), min(len(lines), at+maxContext+1)
	return clipLines(lines[from:to]), at - from
}

// clipLines cuts each line to maxLine bytes, keeping its indentation.
func clipLines(lines []string) []string {
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = clip(l, maxLine)
	}
	return out
}

// Frame texts as stack traces print them, per language. Reading them is
// cheap and partial: a frame none of these match keeps its text as its
// function.
var (
	// Python: File "/app/utils.py", line 42, in filter_forbidden_tags
	pythonFrame = regexp.MustCompile(`^File "([^"]+)", line (\d+)(?:, in (\S.*))?$`)
	// Go: main.handler(0xc000123456) then, on the next line,
	// /go/src/app/main.go:42 +0x1d
	goFrame = regexp.MustCompile(`^(\S.*?)\(.*\)\s*\n\s*(\S+?):(\d+)(?:\s+\+0x[0-9a-fA-F]+)?$`)
	// Java and JavaScript: at com.acme.Cart.total(Cart.java:42),
	// at total (/app/cart.js:42:13), at /app/cart.js:42:13
	atFrame = regexp.MustCompile(`^at\s+(?:(\S.*?)\s*\()?([^()\s]+?):(\d+)(?::\d+)?\)?$`)
	// Ruby: /app/models/cart.rb:42:in 'total' (or `total')
	rubyFrame = regexp.MustCompile("^(\\S+?):(\\d+):in [`'](.+)'$")
)

// parseFrameText reads a frame's file, function and line out of its text.
// Go prints a frame on two lines; the others on one, which Python follows
// with the source line, so only the first line is read.
func parseFrameText(text string) (file, function string, line int) {
	text = strings.TrimSpace(text)
	if len(text) > 2*maxLine {
		return "", "", 0
	}
	if m := goFrame.FindStringSubmatch(text); m != nil {
		return m[2], m[1], atoi(m[3])
	}
	text, _, _ = strings.Cut(text, "\n")
	text = strings.TrimSpace(text)
	if m := pythonFrame.FindStringSubmatch(text); m != nil {
		return m[1], m[3], atoi(m[2])
	}
	if m := atFrame.FindStringSubmatch(text); m != nil {
		return m[2], m[1], atoi(m[3])
	}
	if m := rubyFrame.FindStringSubmatch(text); m != nil {
		return m[1], m[3], atoi(m[2])
	}
	return "", "", 0
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}
