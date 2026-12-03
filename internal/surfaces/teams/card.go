package teams

import (
	"errors"
	"fmt"
	"strings"

	"github.com/xavidop/kojo/internal/surfaces/chat"
)

const (
	// cardVersion is the Adaptive Cards schema version of the approval
	// card: the first one with Action.Execute.
	cardVersion = "1.4"
	cardSchema  = "http://adaptivecards.io/schemas/adaptive-card.json"
	// approvalVerb names the action of an approval button.
	approvalVerb    = "kojo.approval"
	approvalDefault = "Approval needed"
)

// defaultOptions are the buttons of an approval that names none.
var defaultOptions = []chat.Option{
	{Value: "approve", Label: "Approve", Style: "primary"},
	{Value: "deny", Label: "Deny", Style: "danger"},
}

// cardData is the data of an approval button. Teams sends it back with the
// click.
type cardData struct {
	Kojo *cardChoice `json:"kojo,omitempty"`
}

type cardChoice struct {
	Approval string `json:"approval"`
	Value    string `json:"value"`
}

// approvalCard builds the Adaptive Card of an approval: the title, the text,
// then either the buttons or, once it is decided, the outcome.
//
// A button is an Action.Execute, which Teams delivers as an
// adaptiveCard/action invoke. Its fallback is an Action.Submit with the same
// data, for clients that do not know Action.Execute; that click arrives as a
// message. The buttons sit in an ActionSet because some of those clients
// only honour a fallback there.
func approvalCard(ap chat.Approval, withButtons bool, outcome string) (map[string]any, error) {
	title := strings.TrimSpace(ap.Title)
	body := cardSegments(truncate(strings.TrimSpace(ap.Text), maxCardText))
	if title == "" && len(body) == 0 {
		title = approvalDefault
	}

	var elements []any
	if title != "" {
		elements = append(elements, map[string]any{
			"type": "TextBlock", "text": title, "weight": "Bolder", "size": "Medium", "wrap": true,
		})
	}
	elements = append(elements, body...)

	if withButtons {
		actions, err := approvalActions(ap)
		if err != nil {
			return nil, err
		}
		elements = append(elements, map[string]any{"type": "ActionSet", "actions": actions})
	} else if segments := cardSegments(truncate(strings.TrimSpace(outcome), maxCardText)); len(segments) > 0 {
		first, _ := segments[0].(map[string]any)
		if first != nil && first["type"] == "TextBlock" {
			first["isSubtle"], first["separator"], first["spacing"] = true, true, "Medium"
		}
		elements = append(elements, segments...)
	}

	return map[string]any{
		"type":    "AdaptiveCard",
		"$schema": cardSchema,
		"version": cardVersion,
		"body":    elements,
	}, nil
}

// approvalActions builds one button per option.
func approvalActions(ap chat.Approval) ([]any, error) {
	if ap.ID == "" {
		return nil, errors.New("teams: ask approval: the approval has no ID")
	}
	opts := ap.Options
	if len(opts) == 0 {
		opts = defaultOptions
	}
	if len(opts) > maxButtons {
		return nil, fmt.Errorf("teams: ask approval: %d options, Teams shows %d buttons on a card", len(opts), maxButtons)
	}

	seen := make(map[string]bool, len(opts))
	actions := make([]any, 0, len(opts))
	for _, o := range opts {
		switch {
		case o.Value == "":
			return nil, errors.New("teams: ask approval: an option has no value")
		case seen[o.Value]:
			return nil, fmt.Errorf("teams: ask approval: option %q is listed twice", o.Value)
		}
		seen[o.Value] = true

		label := strings.TrimSpace(o.Label)
		if label == "" {
			label = o.Value
		}
		label = truncate(label, maxButtonTitle)
		data := cardData{Kojo: &cardChoice{Approval: ap.ID, Value: o.Value}}
		button := map[string]any{"type": "Action.Execute", "title": label, "verb": approvalVerb, "data": data}
		fallback := map[string]any{"type": "Action.Submit", "title": label, "data": data}
		switch o.Style {
		case "primary":
			button["style"], fallback["style"] = "positive", "positive"
		case "danger":
			button["style"], fallback["style"] = "destructive", "destructive"
		}
		button["fallback"] = fallback
		actions = append(actions, button)
	}
	return actions, nil
}

// cardSegments turns Markdown into the body elements of an Adaptive Card.
// A TextBlock's Markdown has bold, italics, lists and links and nothing
// else, so headings become bold lines and quotes plain ones; code blocks and
// tables are shown line by line in a monospace font, where no Markdown
// applies.
func cardSegments(md string) []any {
	md = strings.NewReplacer("\r\n", "\n", "\r", "\n", stashMark, "", boldMark, "").Replace(md)
	lines := strings.Split(md, "\n")

	var (
		elements []any
		text     strings.Builder
		lastItem bool // the last line written to text is a list item
	)
	flush := func() {
		if t := strings.TrimSpace(text.String()); t != "" {
			elements = append(elements, map[string]any{"type": "TextBlock", "text": t, "wrap": true})
		}
		text.Reset()
		lastItem = false
	}
	write := func(line string, item bool) {
		if text.Len() > 0 {
			// Inside a list one newline starts the next item; anywhere
			// else a TextBlock needs two for a line break.
			if item && lastItem {
				text.WriteString("\n")
			} else {
				text.WriteString("\n\n")
			}
		}
		text.WriteString(line)
		lastItem = item
	}

	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if m := fenceRe.FindStringSubmatch(line); m != nil {
			var code []string
			for i++; i < len(lines) && !closesFence(lines[i], m[1]); i++ {
				code = append(code, lines[i])
			}
			flush()
			elements = append(elements, codeElement(code))
			continue
		}
		if isTableRow(line) && i+1 < len(lines) && isTableRow(lines[i+1]) && tableSepRe.MatchString(lines[i+1]) {
			var rows []string
			for ; i < len(lines) && isTableRow(lines[i]); i++ {
				rows = append(rows, strings.TrimSpace(lines[i]))
			}
			i--
			flush()
			elements = append(elements, codeElement(rows))
			continue
		}
		if converted, item := cardLine(line); converted != "" {
			write(converted, item)
		}
	}
	flush()
	return elements
}

// cardLine converts one line for a TextBlock and reports whether it is a
// list item. Blank lines give nothing: every line is its own paragraph.
func cardLine(line string) (string, bool) {
	if strings.TrimSpace(line) == "" {
		return "", false
	}
	if ruleRe.MatchString(line) {
		return "———", false
	}
	if m := headingRe.FindStringSubmatch(line); m != nil {
		text := strings.TrimSpace(convertInline(strings.NewReplacer("**", "", "__", "").Replace(m[2]), cardText))
		if text == "" {
			return "", false
		}
		return "**" + text + "**", false
	}
	if m := quoteRe.FindStringSubmatch(line); m != nil {
		if alert := alertRe.FindStringSubmatch(strings.TrimSpace(m[1])); alert != nil {
			return "**" + alert[1][:1] + strings.ToLower(alert[1][1:]) + "**", false
		}
		return cardLine(m[1])
	}
	if m := bulletRe.FindStringSubmatch(line); m != nil {
		item := m[2]
		if t := taskRe.FindStringSubmatch(item); t != nil {
			box := "☐ "
			if t[1] != " " {
				box = "☑ "
			}
			return m[1] + "- " + box + convertInline(t[2], cardText), true
		}
		return m[1] + "- " + convertInline(item, cardText), true
	}
	if m := orderedRe.FindStringSubmatch(line); m != nil {
		return m[1] + m[2] + ". " + convertInline(m[3], cardText), true
	}
	return convertInline(strings.TrimSpace(line), cardText), false
}

// codeElement shows lines of code on a card: a shaded container with one
// monospace RichTextBlock per line. A TextRun applies no Markdown, and a
// block per line keeps the line breaks on every client.
func codeElement(code []string) map[string]any {
	if len(code) > maxCardCodeLines {
		code = append(append([]string(nil), code[:maxCardCodeLines]...), ellipsis)
	}
	if len(code) == 0 {
		code = []string{""}
	}
	items := make([]any, 0, len(code))
	for _, line := range code {
		// Leading spaces would collapse; non-breaking ones keep the
		// indentation, and an empty line its height.
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		line = strings.Repeat(" ", len(strings.ReplaceAll(line[:indent], "\t", "    "))) + line[indent:]
		if line == "" {
			line = " "
		}
		items = append(items, map[string]any{
			"type": "RichTextBlock", "spacing": "None",
			"inlines": []any{map[string]any{"type": "TextRun", "text": line, "fontType": "Monospace"}},
		})
	}
	return map[string]any{"type": "Container", "style": "emphasis", "items": items}
}
