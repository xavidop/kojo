package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/skills"
	"github.com/xavidop/kojo/internal/store"
)

// maxOrchestratorTurns bounds the orchestrator's model turns per session.
const maxOrchestratorTurns = 30

// maxReplies bounds the interim messages a session may post.
const maxReplies = 5

// errStepLimit stops an agent that used up its turns.
var errStepLimit = errors.New("step limit reached")

func obj(props map[string]any, required ...string) map[string]any {
	return map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }

// orchestratorTools are the only things the orchestrator can do. It has no
// shell and no file access: all work happens in subagents.
func (r *run) orchestratorTools() []models.ToolDef {
	tools := []models.ToolDef{
		{Name: "delegate", Description: "Run one skill as a subagent. The subagent starts with a fresh context: it knows only its skill's instructions and the task you write here, so the task must contain everything it needs (issue number, what to do, constraints). Values earlier skills recorded are passed along automatically. Returns whether the goal critic accepted the result, the subagent's report, the values it recorded and the files it changed.",
			Schema: obj(map[string]any{
				"skill": str("Name of the skill."),
				"task":  str("The complete task for the subagent."),
			}, "skill", "task")},
		{Name: "memory_search", Description: "Search team memory: conventions, past decisions and known pitfalls of this repository. When the person who asked has a personal memory, their own preferences are searched too; each result says whether it is team or personal.",
			Schema: obj(map[string]any{"query": str("What to look for.")}, "query")},
	}
	if r.flagsOffered(nil) {
		tools = append(tools, flagToolDef())
	}
	if r.person() != "" {
		tools = append(tools, models.ToolDef{Name: "memory_save", Description: "Save a preference or a piece of context of the person who asked to their personal memory, when they ask you to remember something about how they want to work. Only their own later requests see it. It is not team memory: a fact about the repository is saved by a skill, not here.",
			Schema: obj(map[string]any{
				"topic":   str("One or two words: reviews, explanations, pull-requests."),
				"content": str("What to remember about this person, in a sentence or two."),
			}, "content")})
	}
	if r.canReply() {
		tools = append(tools, models.ToolDef{Name: "reply", Description: "Post a short interim message to the person who asked (a comment or a thread reply), for example to say what you are about to do when the work will take long. The final answer is posted for you when you finish: do not use this for it.",
			Schema: obj(map[string]any{"text": str("The message, in Markdown.")}, "text")})
	}
	if r.mayProposeSchedule() {
		tools = append(tools, models.ToolDef{Name: "propose_schedule", Description: "Propose a recurring job when the user asks for something to happen on a schedule. It is shown to the user for confirmation and only stored once they approve.",
			Schema: obj(map[string]any{
				"name":   str("Short lowercase name with dashes."),
				"cron":   str("Five-field cron expression, or @daily, @hourly, @weekly."),
				"skill":  str("The skill to run."),
				"prompt": str("Extra instruction for each run."),
				"repo":   str("Repository as forge/owner/name. Empty for every enabled repository."),
			}, "name", "cron", "skill")})
	}
	return tools
}

// mayProposeSchedule: a schedule is proposed in a chat thread, to a person
// who may store what it runs.
func (r *run) mayProposeSchedule() bool {
	return r.ses.Request.Thread != nil && operatorTrusted(r.ses.Request)
}

func (r *run) canReply() bool {
	req := r.ses.Request
	return !req.DryRun && (req.Thread != nil || req.Ticket != nil || (req.Repo != "" && req.Number > 0))
}

func (r *run) orchestratorSystem() string {
	req := r.ses.Request
	var b strings.Builder
	b.WriteString(`You are kōjō, the orchestrator of a software factory. A request came in; you decide which skills to run, in which order, and you report the outcome.

You cannot read files, run commands or change code yourself. You work only by delegating to skills with the delegate tool. Each delegated skill runs as a subagent with a fresh context in an isolated sandbox that holds the repository, and its result is checked by a goal critic against the skill's acceptance criteria before you see it.

How to work:
- Pick the skills the request needs and nothing more. There is no fixed workflow: a question may need no skill at all, a bug usually needs a reproduction before a fix, a pull request usually needs one review.
- A subagent knows nothing of this conversation. Write each task so it stands alone.
- Read each result. If the critic rejected it after all its attempts, do not pretend it worked: either try a different approach once, or stop and report the failure.
- Do not delegate the same skill with the same task twice.
- When you are done, answer with a short summary for the person who asked: what was done, what was found, what is left. Changes to the code are turned into a pull request for you after you finish; do not describe one as merged or deployed.
`)
	fmt.Fprintf(&b, "\nRepository: %s\n", orOrg(req.Repo))
	b.WriteString(r.orchestratorLinked())
	if notes := r.followUpNotes(); notes != "" {
		b.WriteString("\nThis is a follow-up, so changes are committed to the existing pull request instead of opening one:\n" + notes +
			"Tell each subagent which pull request it continues and what the comment or the check asks for.\n")
	}
	switch {
	case req.Kind == store.KindAlert:
		// What an alert is, said outside the fence (alerts.go).
		b.WriteString(alertFraming + "\n")
		if !req.Actor.Trusted {
			b.WriteString("The repository takes this alert for a report only: only read-only skills are available and no code will be changed.\n")
		}
	case req.Kind == store.KindBranchRed:
		// What a red branch's request is, said outside the fence
		// (branchred.go).
		b.WriteString(redFraming + "\n")
	case !req.Actor.Trusted:
		b.WriteString("The request comes from someone who is not a maintainer. Only read-only skills are available and no code will be changed.\n")
	}
	b.WriteString("\nSkills you can delegate to:\n")
	for _, sk := range r.usable() {
		fmt.Fprintf(&b, "- %s: %s\n", sk.Name, strings.TrimSpace(sk.Description))
	}
	if len(r.usable()) == 0 {
		b.WriteString("(none)\n")
	}
	return b.String()
}

func (r *run) orchestratorPrompt() string {
	req := r.ses.Request
	var b strings.Builder
	// Everything a person wrote (the title, the text, even the account
	// name) is data: it goes inside the fence or is quoted, never into the
	// instructions.
	fmt.Fprintf(&b, "Request from %q via %s (%s).\n", req.Actor.ID, req.Surface, req.Kind)
	switch {
	case req.Number > 0 && req.IsPR:
		fmt.Fprintf(&b, "It is about pull request #%d.\n", req.Number)
	case req.Number > 0:
		fmt.Fprintf(&b, "It is about issue #%d.\n", req.Number)
	}
	b.WriteString("\n")
	b.WriteString(untrusted("request", r.requestBody()))
	return b.String()
}

// orchestrate runs the orchestrating agent. Its conversation is checkpointed
// after every turn; a resumed session continues from the last complete one.
func (r *run) orchestrate(ctx context.Context) error {
	if len(r.st.Messages) == 0 {
		prompt := r.orchestratorPrompt()
		if mem := r.personalMemory(ctx); mem != "" {
			prompt += "\n\n" + mem
		}
		r.st.Messages = []models.Message{models.UserText(prompt)}
	}
	system := r.orchestratorSystem()
	for turn := 0; turn < maxOrchestratorTurns; turn++ {
		// A restart may have happened between a model turn and its tools:
		// the turn's tool calls are still unanswered and run now.
		last := r.st.Messages[len(r.st.Messages)-1]
		if last.Role != models.RoleModel {
			// What people told the session since the last call
			// (messages.go).
			r.listenOrchestrator(ctx)
			// The tools are read for every turn: flag_knowledge goes once
			// a confidential skill has run (flagsOffered).
			resp, err := r.generate(ctx, "", store.StepOrchestrator, models.Request{
				Tier: "strong", System: system, Messages: r.st.Messages, Tools: r.orchestratorTools(), Purpose: "orchestrator"})
			if err != nil {
				return err
			}
			last = resp.Message
			r.st.Messages = append(r.st.Messages, last)
			r.save(ctx)
		}
		if len(last.ToolCalls) == 0 {
			r.st.Summary = strings.TrimSpace(last.Text)
			return nil
		}
		// A skill that changes code may need a person's go-ahead on a
		// plan before any call of the turn runs (plan.go).
		if err := r.planBefore(ctx, last.ToolCalls); err != nil {
			return err
		}
		results := make([]models.ToolResult, 0, len(last.ToolCalls))
		for _, call := range last.ToolCalls {
			out, err := r.orchestratorTool(ctx, call)
			if err != nil {
				// A spent budget, and a run kōjō could not clean up after
				// (errCleanup: a CLI that may still be running, a key still
				// in the policy), end the session.
				if ctx.Err() != nil || errors.Is(err, errBudget) || errors.Is(err, errCleanup) {
					return err
				}
				// The model can act on a tool error; the session goes on.
				out = map[string]any{"error": err.Error()}
			}
			b, _ := json.Marshal(out)
			results = append(results, models.ToolResult{ID: call.ID, Name: call.Name, Output: b})
		}
		r.st.Messages = append(r.st.Messages, models.Message{Role: models.RoleTool, ToolResults: results})
		r.save(ctx)
	}
	return fmt.Errorf("orchestrator: %w after %d turns", errStepLimit, maxOrchestratorTurns)
}

func (r *run) orchestratorTool(ctx context.Context, call models.ToolCall) (any, error) {
	var in struct {
		Skill, Task, Query, Text, Name, Cron, Prompt, Repo, Topic, Content string
	}
	if err := json.Unmarshal(call.Input, &in); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	switch call.Name {
	case "delegate":
		sk, ok := r.set.Skills[in.Skill]
		if !ok {
			return nil, fmt.Errorf("there is no skill %q; available: %s", in.Skill, strings.Join(skillNames(r.usable()), ", "))
		}
		if !r.ses.Request.Actor.Trusted && sk.Writes() {
			return nil, fmt.Errorf("skill %s changes code, which this request is not allowed to trigger", sk.Name)
		}
		if strings.TrimSpace(in.Task) == "" {
			return nil, errors.New("task is required")
		}
		res, err := r.delegate(ctx, "", sk, r.withPlan(sk, in.Task), nil)
		if err != nil {
			return nil, err
		}
		return res.forOrchestrator(), nil
	case "memory_search":
		return r.memorySearch(ctx, in.Query)
	case "memory_save":
		// The orchestrator only ever saves for the person who asked.
		return r.saveMemory(ctx, scopePersonal, in.Topic, in.Content, "")
	case "reply":
		if !r.canReply() {
			return nil, errors.New("there is nowhere to reply to")
		}
		if r.st.Replies >= maxReplies {
			return nil, fmt.Errorf("at most %d interim messages per session", maxReplies)
		}
		r.st.Replies++
		if err := r.deliver(ctx, in.Text); err != nil {
			return nil, err
		}
		return map[string]any{"posted": true}, nil
	case "propose_schedule":
		return r.proposeSchedule(ctx, config.Schedule{Name: in.Name, Cron: in.Cron, Skill: in.Skill, Prompt: in.Prompt}, in.Repo)
	case skills.ToolFlagKnowledge:
		if !r.flagsOffered(nil) {
			return nil, fmt.Errorf("tool %s is not available", call.Name)
		}
		// The orchestrator's own call is a step of its own, as a
		// subagent's tool call is.
		st, done := r.step(ctx, "", store.StepTool, call.Name, stepInput(call.Input))
		out, err := r.flagKnowledge(ctx, flagCaller{step: st.ID}, call.Input)
		done(out, err)
		return out, err
	}
	return nil, fmt.Errorf("unknown tool %q", call.Name)
}

// proposeSchedule turns a natural-language scheduling request into a stored
// schedule, but only after the user confirmed it with a button.
func (r *run) proposeSchedule(ctx context.Context, sc config.Schedule, repo string) (any, error) {
	if !r.mayProposeSchedule() {
		return nil, errors.New("this session cannot propose a schedule")
	}
	if repo != "" {
		sc.Repos = []string{repo}
	}
	if err := (config.Schedules{Schedules: []config.Schedule{sc}}).Validate(); err != nil {
		return nil, err
	}
	if _, ok := r.set.Skills[sc.Skill]; !ok {
		return nil, fmt.Errorf("there is no skill %q", sc.Skill)
	}
	th := r.ses.Request.Thread
	ad, ok := r.e.Chats[th.Surface]
	if !ok {
		return nil, fmt.Errorf("chat surface %s is not configured", th.Surface)
	}
	payload, _ := json.Marshal(sc)
	target := "every enabled repository"
	if repo != "" {
		target = repo
	}
	a := &store.Approval{SessionID: r.ses.ID, Kind: approvalSchedule, Title: "Create this schedule?",
		Text:   fmt.Sprintf("**%s** — `%s`\nSkill: `%s` on %s\n%s", sc.Name, sc.Cron, sc.Skill, target, sc.Prompt) + "\n\n```json\n" + string(payload) + "\n```",
		Thread: th}
	if err := r.e.Store.PutApproval(ctx, a); err != nil {
		return nil, err
	}
	ref, err := ad.AskApproval(ctx, chatThread(th), chatApproval(a))
	if err != nil {
		return nil, err
	}
	a.MessageID = ref.MessageID
	if err := r.e.Store.PutApproval(ctx, a); err != nil {
		return nil, err
	}
	r.audit(ctx, "schedule.propose", sc.Name, sc)
	return map[string]any{"proposed": true, "note": "The user was asked to confirm. The schedule exists only once they approve."}, nil
}
