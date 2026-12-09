package core

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/xavidop/kojo/internal/config"
	"github.com/xavidop/kojo/internal/models"
	"github.com/xavidop/kojo/internal/store"
)

// The curator's operations: the tool it hands its proposal in with, and
// the checks code makes before a person sees it. What the model wrote is a
// claim about what it was shown; checkCuration keeps only the operations
// that name live team memories of the pass's own scope, flags and servers
// it was shown, and evidence that exists, and gives every value it stores a
// bound. What a lesson is, and where it came from, is decided by code.

const (
	// maxCurationOps bounds the operations of one hand-in.
	maxCurationOps = 30
	// maxMemoryBytes bounds the content of a memory the curator writes, and
	// the text of a for_people item, whatever the row it replaces held.
	maxMemoryBytes = 2000
	// curateTopicChars bounds a topic, curateReasonChars the reason of a
	// retire or a dismiss.
	curateTopicChars  = 80
	curateReasonChars = 300
	// curateURLBytes bounds the link an add keeps.
	curateURLBytes = 2048
	// curateDecided is how many of the scope's proposals a person decided
	// are read for the operations they turned down.
	curateDecided = 5
)

// rowOps are the operations of a pass over memory rows, gitOps those of a
// repository whose knowledge is in .factory/memory files.
var (
	rowOps = []string{store.OpMerge, store.OpRewrite, store.OpRetire, store.OpAdd, store.OpNote, store.OpDismiss, store.OpForPeople}
	gitOps = []string{store.OpFile, store.OpRemoveFile, store.OpRetire, store.OpNote, store.OpDismiss, store.OpForPeople}
)

// submitCuration is the tool that hands the proposal in.
var submitCuration = models.ToolDef{Name: "submit_curation",
	Description: "Hand in your proposal, once. A person reads it and chooses which operations are applied. Each operation is checked " +
		"first: one that names a memory, a flag or a server you were not shown, or cites no evidence, is left out. Hand in no " +
		"operations when nothing should change.",
	Schema: obj(map[string]any{
		"summary": str("What the proposal changes and why, in a sentence or two; when nothing should change, why not."),
		"operations": map[string]any{"type": "array", "maxItems": maxCurationOps,
			"description": "At most 30 operations.",
			"items": obj(map[string]any{
				"op": map[string]any{"type": "string", "enum": []string{store.OpMerge, store.OpRewrite, store.OpRetire, store.OpAdd,
					store.OpNote, store.OpDismiss, store.OpForPeople, store.OpFile, store.OpRemoveFile}, "description": "What the operation does."},
				"ids": map[string]any{"type": "array", "items": map[string]any{"type": "string"},
					"description": "merge: the ids of the memories merged into one, two or more."},
				"id":      str("rewrite and retire: the id of the memory. No other operation names a memory."),
				"content": str("merge, rewrite, add and note: the whole text of the memory written, at most 2,000 bytes. file: the whole new content of the file."),
				"topic":   str("merge, rewrite, add and note: a short topic, one line of at most 80 characters."),
				"kind": map[string]any{"type": "string", "enum": []string{store.MemoryFact, store.MemoryProcedure},
					"description": "merge, rewrite and add: fact or procedure. A lesson from a review stays a lesson whatever this says."},
				"skill":    str("add: the skill the memory is about, when it is about one."),
				"server":   str("note: the MCP server the note is about."),
				"url":      str("add: the link a source's result gave for what the memory says, when it came from a source."),
				"path":     str("file and remove_file: the file, relative to .factory/memory. retire, where the knowledge is in files: the file the memory was folded into."),
				"flag":     str("dismiss and for_people: the reference of the flag decided (F3)."),
				"reason":   str("retire and dismiss: why, in at most 300 characters."),
				"text":     str("for_people: the text you suggest a person writes, at most 2,000 bytes."),
				"evidence": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The references of the evidence the operation rests on (F3, M12, L2, N1, S4): at least one."},
			}, "op", "evidence"),
		},
	}, "summary", "operations")}

// parseCuration reads the arguments of submit_curation. More than
// maxCurationOps operations, or arguments that do not decode, is an error
// the model is answered with, so it can hand in again. An operation's id
// joins its ids, a for_people text is its content, and a flag is still the
// reference the model wrote: checkCuration resolves and checks the rest.
func parseCuration(input json.RawMessage) (string, []store.CurationOp, error) {
	var in struct {
		Summary    string `json:"summary"`
		Operations []struct {
			Op       string   `json:"op"`
			IDs      []string `json:"ids"`
			ID       string   `json:"id"`
			Content  string   `json:"content"`
			Topic    string   `json:"topic"`
			Kind     string   `json:"kind"`
			Skill    string   `json:"skill"`
			Server   string   `json:"server"`
			URL      string   `json:"url"`
			Path     string   `json:"path"`
			Flag     string   `json:"flag"`
			Reason   string   `json:"reason"`
			Text     string   `json:"text"`
			Evidence []string `json:"evidence"`
		} `json:"operations"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", nil, fmt.Errorf("invalid arguments: %w", err)
	}
	if len(in.Operations) > maxCurationOps {
		return "", nil, fmt.Errorf("%d operations: hand in at most %d", len(in.Operations), maxCurationOps)
	}
	ops := make([]store.CurationOp, 0, len(in.Operations))
	for _, o := range in.Operations {
		op := store.CurationOp{Op: strings.ToLower(strings.TrimSpace(o.Op)), IDs: o.IDs, Content: o.Content, Topic: o.Topic, Kind: o.Kind,
			Skill: o.Skill, Server: o.Server, URL: o.URL, Path: o.Path, Flag: o.Flag, Reason: o.Reason, Evidence: o.Evidence}
		if o.ID != "" {
			op.IDs = append(op.IDs, o.ID)
		}
		if op.Op == store.OpForPeople && o.Text != "" {
			op.Content = o.Text
		}
		ops = append(ops, op)
	}
	return strings.TrimSpace(in.Summary), ops, nil
}

// curateInput is what the checks of a pass's hand-in compare it with.
type curateInput struct {
	// Scope is org or repo:<id>; Git says the scope's knowledge is in
	// .factory/memory files.
	Scope string
	Git   bool
	// Set is the working set the pass was shown: its flags are the ones a
	// dismiss or a for_people item may decide, and its servers (those of
	// the session's configuration) the ones a note may name.
	Set *workingSet
	// Refs are every reference an operation may cite: the set's Evidence,
	// then the S<n> of what the scope's sources answered.
	Refs []store.Evidence
	// SourceLinks are the links each source result held, by reference: an
	// add's url must be one of those of a reference it cites.
	SourceLinks map[string][]string
}

// checkCuration checks the operations the curator handed in, in their
// order, and keeps those that pass and do not repeat one it kept (the same
// opKey), numbered O1, O2, ... What it reads of the store is read now: a
// memory retired or moved since the set was built fails. dropped has one
// line for each operation that went, and one for each part of a kept one
// that was left out (references nobody showed the pass, a url):
// "operation <n> (<op>): <why>", n its position in the hand-in. The reasons
// are fixed words that hold no more of the model's text than a reference,
// an ID or a kind, made one short line. err is a store failure only.
func (e *Engine) checkCuration(ctx context.Context, in curateInput, ops []store.CurationOp) ([]store.CurationOp, []string, error) {
	c := &opCheck{e: e, in: in, refs: map[string]store.Evidence{}, servers: map[string]bool{}, rows: map[string]*store.Memory{},
		claimed: map[string]int{}, declined: map[string]string{}}
	for _, ev := range in.Refs {
		if _, ok := c.refs[ev.Ref]; !ok {
			c.refs[ev.Ref] = ev
		}
	}
	if in.Set != nil {
		for _, s := range in.Set.Servers {
			c.servers[s.Name] = true
		}
	}
	if len(ops) > 0 {
		decided, err := e.decidedCurations(ctx, in.Scope)
		if err != nil {
			return nil, nil, err
		}
		for _, p := range decided {
			for _, op := range turnedDown(p) {
				if key := opKey(op); c.declined[key] == "" {
					c.declined[key] = p.ID
				}
			}
		}
	}
	var kept []store.CurationOp
	var dropped []string
	// repeats is, by opKey, the position of the kept operation that has it.
	repeats := map[string]int{}
	for i, raw := range ops {
		label := fmt.Sprintf("operation %d (%s)", i+1, cmp.Or(plainLine(strings.ToLower(strings.TrimSpace(raw.Op)), 32), "-"))
		k, why, err := c.check(ctx, raw)
		if err != nil {
			return nil, nil, err
		}
		key := ""
		if why == "" {
			key = opKey(k.op)
			if p := repeats[key]; p > 0 {
				why = fmt.Sprintf("it repeats operation %d", p)
			}
		}
		if why != "" {
			dropped = append(dropped, label+": "+why)
			continue
		}
		repeats[key] = i + 1
		for _, claim := range k.claims {
			c.claimed[claim] = i + 1
		}
		// Until the files are checked an operation is known by its label.
		k.op.ID = label
		kept = append(kept, k.op)
		for _, op := range k.extra {
			op.ID = label
			kept = append(kept, op)
		}
		for _, note := range k.notes {
			dropped = append(dropped, label+": "+note)
		}
	}
	if in.Git {
		var base map[string]string
		if in.Set != nil {
			base = in.Set.Files
		}
		var more []string
		kept, more = checkFiles(base, kept)
		dropped = append(dropped, more...)
	}
	for i := range kept {
		kept[i].ID = fmt.Sprintf("O%d", i+1)
	}
	return kept, dropped, nil
}

// opCheck is one checkCuration: what it compares with, the memories read so
// far and what the operations kept so far name.
type opCheck struct {
	e       *Engine
	in      curateInput
	refs    map[string]store.Evidence
	servers map[string]bool
	// rows are the memories read, by ID; nil for an ID that names none.
	rows map[string]*store.Memory
	// claimed is, for each memory ("m:<id>"), server's note ("n:<server>")
	// and flag ("f:<id>") a kept operation names, that operation's position.
	claimed map[string]int
	// declined is, by opKey, the proposal in which a person turned the
	// operation down.
	declined map[string]string
}

// candidate is an operation being checked: what will be kept of it, the
// memories it names, what it claims and the notes on parts left out.
// extra are operations kept right after it, which it brings: in git mode,
// the retire of a row note a note's file replaces.
type candidate struct {
	op     store.CurationOp
	rows   []*store.Memory
	claims []string
	notes  []string
	extra  []store.CurationOp
}

// check runs the checks on one operation, in their order, and builds the
// operation that is kept from the fields that operation takes. why says why
// it is dropped.
func (c *opCheck) check(ctx context.Context, raw store.CurationOp) (*candidate, string, error) {
	k := &candidate{op: store.CurationOp{Op: strings.ToLower(strings.TrimSpace(raw.Op))}}
	if why := c.mode(k.op.Op); why != "" { // 1
		return nil, why, nil
	}
	if why := c.evidence(k, raw.Evidence); why != "" { // 2
		return nil, why, nil
	}
	if why, err := c.memories(ctx, k, raw); err != nil || why != "" { // 3 and 4
		return nil, why, err
	}
	var why string
	var err error
	switch k.op.Op {
	case store.OpMerge, store.OpRewrite:
		why = c.replacement(k, raw) // 5 and 6
	case store.OpAdd:
		why = c.addition(k, raw) // 5 and 9
	case store.OpNote:
		why = c.note(k, raw) // 5 and 7
		if why == "" && c.in.Git {
			// In git mode a note is the file sources/<server>.md.
			why, err = c.gitNote(ctx, k)
		}
	case store.OpRetire:
		why = c.retiredNote(k) // 7
		if c.in.Git {
			// The file the memory was folded into (checkFiles).
			k.op.Path = raw.Path
		}
	case store.OpDismiss, store.OpForPeople:
		why = c.decision(k, raw) // 8
	case store.OpFile:
		// As written: checkFiles checks the path and the content.
		k.op.Path, k.op.Content = raw.Path, raw.Content
		if server, ok := noteServer(raw.Path); ok && c.servers[server] {
			why, err = c.fileNote(ctx, k, server, true) // 7
		}
	case store.OpRemoveFile:
		k.op.Path = raw.Path
	}
	if err != nil || why != "" {
		return nil, why, err
	}
	if p := c.declined[opKey(k.op)]; p != "" { // 10
		return nil, "a person turned the same operation down in proposal " + p, nil
	}
	return k, "", nil
}

// mode is check 1: the operation exists, and in this mode.
func (c *opCheck) mode(op string) string {
	ops := rowOps
	if c.in.Git {
		ops = gitOps
	}
	switch {
	case slices.Contains(ops, op):
		return ""
	case op == store.OpFile || op == store.OpRemoveFile:
		return "only a repository whose knowledge is in git writes files"
	case slices.Contains(rowOps, op):
		return "a repository whose knowledge is in git changes it with file operations"
	}
	return "there is no such operation"
}

// evidence is check 2: the references the operation cites that exist, each
// once. None left drops it.
func (c *opCheck) evidence(k *candidate, refs []string) string {
	var unknown []string
	for _, r := range refs {
		r = modelRef(r)
		if r == "" || slices.Contains(k.op.Evidence, r) || slices.Contains(unknown, r) {
			continue
		}
		if _, ok := c.refs[r]; !ok {
			unknown = append(unknown, r)
			continue
		}
		k.op.Evidence = append(k.op.Evidence, r)
	}
	switch {
	case len(k.op.Evidence) == 0:
		return "it cites no evidence the pass was shown"
	case len(unknown) == 1:
		k.notes = append(k.notes, "kept without the 1 reference it cites that the pass was not shown")
	case len(unknown) > 1:
		k.notes = append(k.notes, fmt.Sprintf("kept without the %d references it cites that the pass was not shown", len(unknown)))
	}
	return ""
}

// memories are checks 3 and 4: the memories an operation names, resolved
// from references and each named once, are live team memories of the
// pass's scope in the store now, as many as the operation takes, and no
// operation kept before names one.
func (c *opCheck) memories(ctx context.Context, k *candidate, raw store.CurationOp) (string, error) {
	ids, repeated := c.memoryIDs(raw.IDs)
	switch k.op.Op {
	case store.OpMerge:
		if len(ids) < 2 && repeated {
			return "its ids name one memory: a merge needs two or more", nil
		}
		if len(ids) < 2 {
			return "a merge needs two or more memories", nil
		}
		if len(ids) > curateMaxMemories {
			return fmt.Sprintf("it names more than %d memories", curateMaxMemories), nil
		}
	case store.OpRewrite, store.OpRetire:
		if len(ids) != 1 {
			return "a " + k.op.Op + " names exactly one memory", nil
		}
	default:
		if len(ids) > 0 {
			return "only merge, rewrite and retire name memories", nil
		}
		return "", nil
	}
	if k.op.Op == store.OpRetire {
		reason, why := reasonFor(store.OpRetire, raw.Reason)
		if why != "" {
			return why, nil
		}
		k.op.Reason = reason
	}
	repo := scopeRepo(c.in.Scope)
	for _, id := range ids {
		m, err := c.row(ctx, id)
		if err != nil {
			return "", err
		}
		switch {
		case m == nil:
			return plainLine(id, 64) + " is not a memory", nil
		case m.Person != "":
			return id + " is a personal memory", nil
		case m.Retired():
			return id + " is retired", nil
		case m.Repo != repo:
			return id + " is a memory of another scope", nil
		case m.Kind == store.MemorySource && k.op.Op != store.OpRetire:
			return id + " is a note on a source, which only a note operation changes", nil
		}
		k.rows = append(k.rows, m)
	}
	for _, id := range ids {
		if p := c.claimed["m:"+id]; p > 0 {
			return fmt.Sprintf("%s is already named by operation %d", id, p), nil
		}
		k.claims = append(k.claims, "m:"+id)
	}
	k.op.IDs = ids
	return "", nil
}

// memoryIDs resolves the memories an operation names: a reference of a
// memory, a lesson or a note (M3, l1) is its memory's ID, anything else is
// taken as an ID. Each memory is named once; repeated says one was named
// more than once (a new review lesson is both M<n> and L<n>).
func (c *opCheck) memoryIDs(names []string) (ids []string, repeated bool) {
	seen := map[string]bool{}
	for _, s := range names {
		s = strings.TrimSpace(s)
		if ev, ok := c.refs[modelRef(s)]; ok && ev.MemoryID != "" {
			s = ev.MemoryID
		}
		if s == "" {
			continue
		}
		if seen[s] {
			repeated = true
			continue
		}
		seen[s] = true
		ids = append(ids, s)
	}
	return ids, repeated
}

// row reads a memory once per check; nil when no memory has the ID.
func (c *opCheck) row(ctx context.Context, id string) (*store.Memory, error) {
	if m, ok := c.rows[id]; ok {
		return m, nil
	}
	m, err := c.e.Store.GetMemory(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		m, err = nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read a memory the curator names: %w", err)
	}
	c.rows[id] = m
	return m, nil
}

// replacement is checks 5 and 6 for a merge or a rewrite. What replaces
// lessons is a lesson of their one skill, whatever kind and skill the model
// wrote; anything else is a fact or a procedure: the kind the model wrote,
// else the one the replaced memories share, else fact. Its skill is the one
// the replaced memories share, or none, never the model's. Either way it
// keeps the origins of what it replaces.
func (c *opCheck) replacement(k *candidate, raw store.CurationOp) string {
	var why string
	if k.op.Content, k.op.Topic, why = memoryText(raw.Content, raw.Topic); why != "" {
		return why
	}
	lessons := 0
	for _, m := range k.rows {
		if m.Kind == store.MemoryLesson {
			lessons++
		}
	}
	switch {
	case lessons == 0:
		kind, why := writableKind(raw.Kind)
		if why != "" {
			return why
		}
		k.op.Kind = cmp.Or(kind, shared(k.rows, func(m *store.Memory) string { return m.Kind }), store.MemoryFact)
		k.op.Skill = shared(k.rows, func(m *store.Memory) string { return m.Skill })
	case lessons < len(k.rows):
		return "it merges lessons with memories that are not lessons"
	default:
		for _, m := range k.rows[1:] {
			if m.Skill != k.rows[0].Skill {
				return "it merges lessons of more than one skill"
			}
		}
		k.op.Kind, k.op.Skill = store.MemoryLesson, k.rows[0].Skill
	}
	k.op.Origins = originsOf(k.rows)
	return ""
}

// addition is checks 5 and 9 for an add: its text, a fact or a procedure
// (fact when it names none), a skill's name, and a url only when it is one
// http or https link of at most curateURLBytes bytes with no white space,
// control or format character, which a source it cites gave.
func (c *opCheck) addition(k *candidate, raw store.CurationOp) string {
	var why string
	if k.op.Content, k.op.Topic, why = memoryText(raw.Content, raw.Topic); why != "" {
		return why
	}
	kind, why := writableKind(raw.Kind)
	if why != "" {
		return why
	}
	k.op.Kind = cmp.Or(kind, store.MemoryFact)
	if k.op.Skill = strings.TrimSpace(raw.Skill); k.op.Skill != "" && !config.SkillNameRE.MatchString(k.op.Skill) {
		return "its skill is not a skill's name"
	}
	link := strings.TrimSpace(raw.URL)
	if link == "" {
		return ""
	}
	if strings.ContainsFunc(link, func(r rune) bool { return unicode.IsSpace(r) || unicode.In(r, unicode.Cc, unicode.Cf) }) {
		k.notes = append(k.notes, "kept without its url, which holds white space or a control or format character")
		return ""
	}
	if len(link) > curateURLBytes {
		k.notes = append(k.notes, fmt.Sprintf("kept without its url, which is longer than %d bytes", curateURLBytes))
		return ""
	}
	if u, err := url.Parse(link); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		k.notes = append(k.notes, "kept without its url, which is not an http or https link")
		return ""
	}
	for _, ref := range k.op.Evidence {
		if slices.Contains(c.in.SourceLinks[ref], link) {
			// Stored as the source gave it, as the link of the memory the
			// add makes. Nothing writes it into a chat message or a pull
			// request description.
			k.op.URL = link
			return ""
		}
	}
	k.notes = append(k.notes, "kept without its url, which no source it cites gave")
	return ""
}

// note is checks 5 and 7 for a note: its text, and a server of the scope
// whose note no operation kept before changes.
func (c *opCheck) note(k *candidate, raw store.CurationOp) string {
	var why string
	if k.op.Content, k.op.Topic, why = memoryText(raw.Content, raw.Topic); why != "" {
		return why
	}
	server := strings.TrimSpace(raw.Server)
	if !c.servers[server] {
		return "it names no MCP server of this scope"
	}
	if why := c.noteClaim(k, server); why != "" {
		return why
	}
	k.op.Server, k.op.Kind = server, store.MemorySource
	return ""
}

// retiredNote is check 7 for a retire: retiring a server's note changes it,
// as a note on that server does, so only one operation of a proposal does
// either.
func (c *opCheck) retiredNote(k *candidate) string {
	if m := k.rows[0]; m.Kind == store.MemorySource && m.Server != "" {
		return c.noteClaim(k, m.Server)
	}
	return ""
}

func (c *opCheck) noteClaim(k *candidate, server string) string {
	if p := c.claimed["n:"+server]; p > 0 {
		return fmt.Sprintf("operation %d already changes the note on %s", p, server)
	}
	k.claims = append(k.claims, "n:"+server)
	return ""
}

// decision is check 8 for a dismiss or a for_people item: a flag of the
// set, by its reference, that no operation kept before decides; a dismiss's
// reason or a for_people text.
func (c *opCheck) decision(k *candidate, raw store.CurationOp) string {
	written := strings.TrimSpace(raw.Flag)
	if written == "" {
		return "it names no flag"
	}
	var ev store.Evidence
	ok := false
	if c.in.Set != nil {
		ev, ok = c.in.Set.ref(modelRef(written))
	}
	if !ok || ev.Kind != store.EvidenceFlag || ev.FlagID == "" {
		return plainLine(written, 64) + " is not a flag the pass was shown"
	}
	if p := c.claimed["f:"+ev.FlagID]; p > 0 {
		return fmt.Sprintf("operation %d already decides %s", p, ev.Ref)
	}
	k.claims = append(k.claims, "f:"+ev.FlagID)
	k.op.Flag = ev.FlagID
	if k.op.Op == store.OpDismiss {
		var why string
		k.op.Reason, why = reasonFor(store.OpDismiss, raw.Reason)
		return why
	}
	k.op.Content = strings.TrimSpace(raw.Content)
	return textWhy("text", k.op.Content)
}

// memoryText checks the text of a memory an operation writes: content of 1
// to maxMemoryBytes bytes and a topic of one plain line (no control or
// format character) of at most curateTopicChars characters, each trimmed.
// why is empty when they pass.
func memoryText(content, topic string) (string, string, string) {
	content, topic = strings.TrimSpace(content), strings.TrimSpace(topic)
	if why := textWhy("content", content); why != "" {
		return "", "", why
	}
	if utf8.RuneCountInString(topic) > curateTopicChars || strings.ContainsFunc(topic, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	}) {
		return "", "", fmt.Sprintf("its topic is not one plain line of at most %d characters", curateTopicChars)
	}
	return content, topic, ""
}

// textWhy says why a trimmed text is not 1 to maxMemoryBytes bytes.
func textWhy(noun, s string) string {
	switch {
	case s == "":
		return "its " + noun + " is empty"
	case len(s) > maxMemoryBytes:
		return fmt.Sprintf("its %s is %d bytes, more than %d", noun, len(s), maxMemoryBytes)
	}
	return ""
}

// reasonFor checks the reason of a retire or a dismiss: there is one, of at
// most curateReasonChars characters.
func reasonFor(op, reason string) (string, string) {
	reason = strings.TrimSpace(reason)
	switch {
	case reason == "":
		return "", "a " + op + " needs a reason"
	case utf8.RuneCountInString(reason) > curateReasonChars:
		return "", fmt.Sprintf("its reason is longer than %d characters", curateReasonChars)
	}
	return reason, ""
}

// writableKind is the kind the model wrote for a memory that is not a
// lesson: fact, procedure, or none. Any other word, source and lesson
// included, is refused, so the model's word never stores one.
func writableKind(kind string) (string, string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if kind == "" || kind == store.MemoryFact || kind == store.MemoryProcedure {
		return kind, ""
	}
	return "", fmt.Sprintf("its kind %q is not fact or procedure", plainLine(kind, 32))
}

// shared is the value every memory of rows has, or "".
func shared(rows []*store.Memory, of func(*store.Memory) string) string {
	v := of(rows[0])
	for _, m := range rows[1:] {
		if of(m) != v {
			return ""
		}
	}
	return v
}

// originsOf are the origins of what replaces rows, in their order: each
// row's own origins, or, for a row with none, its own source and link at
// the time it was saved. A row with origins was written by the curator: its
// own source is a proposal, which taught nothing, so it is not one of them
// (taughtSince reads a lesson the same way). Each source and link is kept
// once, at the earliest time it was learned; a row with neither adds
// nothing.
func originsOf(rows []*store.Memory) []store.MemoryOrigin {
	var out []store.MemoryOrigin
	for _, m := range rows {
		own := m.Origins
		if len(own) == 0 {
			own = []store.MemoryOrigin{{Source: m.Source, URL: m.URL, At: m.CreatedAt}}
		}
		for _, o := range own {
			if o.Source == "" && o.URL == "" {
				continue
			}
			i := slices.IndexFunc(out, func(p store.MemoryOrigin) bool { return p.Source == o.Source && p.URL == o.URL })
			switch {
			case i < 0:
				out = append(out, o)
			case out[i].At.IsZero() || (!o.At.IsZero() && o.At.Before(out[i].At)):
				out[i].At = o.At
			}
		}
	}
	return out
}

// modelRef is a reference as the model wrote it, made the set's form: no
// space around it, upper case (m1 is M1).
func modelRef(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// opKey identifies an operation across proposals: what it does, the
// memories it names in any order, its flag, server and path, and the
// SHA-256 of the words of its content, whatever their case, spacing and
// punctuation (normalizeLesson). Its topic, kind, reason and evidence are
// not part of it.
func opKey(op store.CurationOp) string {
	ids := slices.Clone(op.IDs)
	slices.Sort(ids)
	sum := sha256.Sum256([]byte(normalizeLesson(op.Content)))
	return strings.Join([]string{op.Op, strings.Join(ids, ","), op.Flag, op.Server, op.Path, hex.EncodeToString(sum[:])}, "\x00")
}

// decidedCurations returns the last curateDecided proposals of scope a
// person decided, newest first: rejected, applied or partly applied. The
// statuses are listed apart, so proposals nobody decided (failed, expired,
// with nothing to propose) never push a decided one out.
func (e *Engine) decidedCurations(ctx context.Context, scope string) ([]store.Curation, error) {
	var out []store.Curation
	for _, status := range []string{store.CurationRejected, store.CurationApplied, store.CurationPartlyApplied} {
		list, err := e.Store.ListCurations(ctx, store.CurationFilter{Scope: scope, Status: status, Limit: curateDecided})
		if err != nil {
			return nil, fmt.Errorf("list the proposals people decided: %w", err)
		}
		out = append(out, list...)
	}
	// IDs grow with time, and both stores list by ID.
	slices.SortFunc(out, func(a, b store.Curation) int { return strings.Compare(b.ID, a.ID) })
	if len(out) > curateDecided {
		out = out[:curateDecided]
	}
	return out, nil
}

// turnedDown returns the operations a person turned down in a proposal
// they decided: every one of a proposal rejected before it was approved
// (they carry no decision), and of any other the declined ones without a
// Note, which the approver did not choose or whose pull request was closed
// unmerged. One applied at approval was not turned down when its pull
// request closed later. One declined with a Note was chosen, and declined
// because what it named had changed since it was written (planApply): that
// is not a person's no, and the same operation may be proposed again. Each
// carries the curator's own content and topic, not an approver's edit,
// which later passes never read.
func turnedDown(c store.Curation) []store.CurationOp {
	var out []store.CurationOp
	for _, op := range c.Operations {
		whole := op.Decision == "" && c.Status == store.CurationRejected
		if !whole && (op.Decision != store.OpDeclined || op.Note != "") {
			continue
		}
		op.Content, op.Topic = cmp.Or(op.Original, op.Content), cmp.Or(op.OriginalTopic, op.Topic)
		op.EditedBy, op.Original, op.OriginalTopic = "", "", ""
		out = append(out, op)
	}
	return out
}
