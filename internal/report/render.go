package report

import (
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"strings"
	"time"
)

// css is the page's only style, inline so the page is one self-contained
// file. The Content-Security-Policy allows it by its hash, and nothing else.
//
//go:embed page.css
var css string

// styleHash is the CSP source of css.
var styleHash = func() string {
	sum := sha256.Sum256([]byte(css))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}()

// csp lets the page apply its own style and load nothing: no script, no
// image, no frame, no form, no base URL.
var csp = "default-src 'none'; style-src " + styleHash + "; img-src data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// SetHeaders sets the security headers of a report page or a page of its
// errors. The link in the address bar is the report's key, so no Referer
// carries it anywhere and nothing indexes, caches or frames the page.
func SetHeaders(h http.Header) {
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", csp)
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Robots-Tag", "noindex, nofollow, noarchive")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cache-Control", "no-store")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

var funcs = template.FuncMap{
	"date": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.UTC().Format("2006-01-02 15:04 UTC")
	},
	"money": func(v float64) string { return fmt.Sprintf("$%.2f", v) },
	"tokens": func(n int64) string {
		switch {
		case n >= 1_000_000:
			return fmt.Sprintf("%.1fM", float64(n)/1e6)
		case n >= 1000:
			return fmt.Sprintf("%.1fk", float64(n)/1e3)
		}
		return fmt.Sprint(n)
	},
	"score": func(v float64) string { return fmt.Sprintf("%.2f", v) },
	"words": func(s string) string { return strings.ReplaceAll(s, "_", " ") },
	"detail": func(s Step) bool {
		return s.Command != "" || len(s.Fields) > 0 || len(s.Outputs) > 0 || s.Error != "" || s.Note != "" || len(s.Lines) > 0
	},
	"outcomeKind": func(r *Report) string {
		switch {
		case r.Failed || (r.Outcome != "" && !r.Passed):
			return "fail"
		case r.Outcome == "merged" || r.Outcome == "pr_opened":
			return "ok"
		}
		return "line"
	},
	"riskKind": func(level string) string {
		switch level {
		case "high":
			return "fail"
		case "medium":
			return "warn"
		}
		return "ok"
	},
}

var tmpl = template.Must(template.New("page").Funcs(funcs).Parse(strings.Replace(pageHTML, "/*CSS*/", css, 1)))

// Render writes the report page.
func Render(w io.Writer, r *Report) error {
	return tmpl.ExecuteTemplate(w, "page", r)
}

// RenderError writes the page a link that does not open a report gets.
func RenderError(w io.Writer, title, text string) error {
	return tmpl.ExecuteTemplate(w, "error", map[string]string{"Title": title, "Text": text})
}

const pageHTML = `{{define "head"}}<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<meta name="robots" content="noindex, nofollow, noarchive">
<meta name="referrer" content="no-referrer">
<link rel="icon" href="data:,">
<title>{{.}} · kōjō session report</title>
<style>/*CSS*/</style>
</head>
{{end}}

{{define "logo"}}<svg viewBox="0 0 64 64" aria-hidden="true"><rect x="6" y="8" width="52" height="9" rx="2" fill="currentColor"/><rect x="25" y="19" width="14" height="7" rx="1.5" fill="currentColor"/><rect x="25" y="28" width="14" height="7" rx="1.5" fill="#FF5A1F"/><rect x="25" y="37" width="14" height="7" rx="1.5" fill="currentColor"/><rect x="6" y="46" width="52" height="9" rx="2" fill="currentColor"/></svg>{{end}}

{{define "error"}}{{template "head" .Title}}<body>
<header class="top">{{template "logo"}}<strong>kōjō</strong><span>session report</span></header>
<main class="page">
<h1 class="title">{{.Title}}</h1>
<p class="muted">{{.Text}}</p>
</main>
</body>
</html>
{{end}}

{{define "page"}}{{template "head" .Title}}<body>
<header class="top">{{template "logo"}}<strong>kōjō</strong><span>session report</span><span class="faint">Read-only{{if not .Expires.IsZero}} · this link works until {{date .Expires}}{{end}}</span></header>
<main class="page">
<div class="crumbs"><span class="mono">{{.Repo}}</span>{{if .Target}} · {{.Target}}{{end}} · <span class="mono">{{.ID}}</span></div>
<h1 class="title">{{.Title}}</h1>
<div class="facts">
<div class="fact"><div class="fact__label">Status</div><div class="fact__value fact__value--text"><span class="blk blk--{{.Status}}"></span>{{.Status}}</div></div>
{{if .Outcome}}<div class="fact"><div class="fact__label">Outcome</div><div class="fact__value fact__value--text"><span class="tag tag--{{outcomeKind .}}">{{words .Outcome}}</span></div></div>{{end}}
<div class="fact"><div class="fact__label">Cost</div><div class="fact__value">{{money .CostUSD}}</div></div>
<div class="fact"><div class="fact__label">Tokens in / out</div><div class="fact__value">{{tokens .TokensIn}} / {{tokens .TokensOut}}</div></div>
<div class="fact"><div class="fact__label">Duration</div><div class="fact__value">{{if .Duration}}{{.Duration}}{{else}}—{{end}}</div></div>
<div class="fact"><div class="fact__label">Steps</div><div class="fact__value">{{len .Steps}}</div></div>
<div class="fact"><div class="fact__label">Started</div><div class="fact__value fact__value--text">{{date .Started}}</div></div>
</div>
<p class="banner">A read-only report of one session of kōjō, shared by link. It shows what the session did: its tool calls and commands, the goal critic's verdict, the risk assessment and the change, each block of it with the step that wrote it. Some details are left out; the list is below.</p>
{{if .Failed}}<p class="banner banner--error"><strong>The session failed.</strong> The goal critic's report says what was not met.</p>{{end}}
{{if .DryRun}}<p class="banner banner--warn"><strong>A dry run.</strong> Nothing of this session was pushed or posted.</p>{{end}}
<div class="grid">
<div>
{{if .Summary}}<section class="panel"><div class="panel__head"><h2 class="panel__title">Summary</h2></div><div class="panel__body md">{{.Summary}}</div></section>{{end}}
{{if .CriticReport}}<section class="panel"><div class="panel__head"><h2 class="panel__title">Goal critic</h2><span class="panel__meta">{{if .Passed}}accepted{{else}}not accepted{{end}}</span></div><div class="panel__body md">{{.CriticReport}}</div></section>{{end}}
<section class="panel"><div class="panel__head"><h2 class="panel__title">Request</h2></div><div class="panel__body"><dl class="kv">
{{if .Text}}<dt>Asked</dt><dd>{{.Text}}</dd>{{else if .TextLeftOut}}<dt>Asked</dt><dd class="faint">{{.TextLeftOut}}</dd>{{end}}
{{if .Actor}}<dt>By</dt><dd>{{.Actor}}</dd>{{end}}
<dt>Trigger</dt><dd>{{words .Trigger}}{{if .Surface}} via {{.Surface}}{{end}}</dd>
{{if .Repo}}<dt>Repository</dt><dd class="mono">{{.Repo}}</dd>{{end}}
{{if .Target}}<dt>Target</dt><dd>{{.Target}}</dd>{{end}}
</dl></div></section>
</div>
<aside>
{{with .Risk}}<section class="panel"><div class="panel__head"><h2 class="panel__title">Risk assessment</h2></div><div class="panel__body">
<div><span class="tag tag--{{riskKind .Level}}">{{.Level}}</span> <span class="mono">score {{score .Score}} of 1</span></div>
<div class="risk__scale" role="img" aria-label="Risk score {{score .Score}} on a scale from 0, safe, to 1, risky"><span class="risk__pin p{{.Pin}}"></span></div>
{{if .Reasons}}<ul class="vlist">{{range .Reasons}}<li>– {{.}}</li>{{end}}</ul>{{end}}
</div></section>{{end}}
{{if .PullRequests}}<section class="panel"><div class="panel__head"><h2 class="panel__title">Pull requests</h2></div><div class="panel__body"><ul class="vlist">
{{range .PullRequests}}<li><span class="mono">{{.Repo}}</span> {{if .URL}}<a href="{{.URL}}" rel="nofollow noopener noreferrer">#{{.Number}}</a>{{else}}#{{.Number}}{{end}}{{if .Draft}} <span class="tag tag--line">draft</span>{{end}}</li>{{end}}
</ul></div></section>{{end}}
<section class="panel"><div class="panel__head"><h2 class="panel__title">Left out of this page</h2></div><div class="panel__body"><ul class="leftout">{{range .LeftOut}}<li>{{.}}</li>{{end}}</ul></div></section>
</aside>
</div>

<section class="section" id="steps"><div class="section__head"><h2 class="section__title">Steps</h2><span class="section__meta">every step the session took, in order{{if .StepsLeftOut}}; {{.StepsLeftOut}} more after these are not listed{{end}}{{if .MCPStepsLeftOut}}; {{.MCPStepsLeftOut}} call{{if ne .MCPStepsLeftOut 1}}s{{end}} of MCP servers' tools {{if ne .MCPStepsLeftOut 1}}are{{else}}is{{end}} not listed{{end}}</span></div>
{{if .Steps}}<div class="steps">
{{range .Steps}}<details class="step d{{.Depth}}{{if .Failed}} step--failed{{end}}{{if not (detail .)}} step--leaf{{end}}" id="step-{{.Seq}}">
<summary><span class="step__seq">{{.Seq}}</span><span class="step__kind">{{.Kind}}</span><span class="step__name">{{.Name}}</span>{{if .Failed}}<span class="tag tag--fail">failed</span>{{end}}{{if .Running}}<span class="tag tag--warn">running</span>{{end}}{{if .Purpose}}<span class="step__purpose">{{.Purpose}}</span>{{end}}<span class="step__meta">{{if .Model}}{{.Model}} · {{tokens .TokensIn}}/{{tokens .TokensOut}} · {{money .CostUSD}} · {{end}}{{.Duration}}</span></summary>
{{if detail .}}<div class="step__body">
{{if .Command}}<div class="term"><div class="term__cmd">{{.Command}}</div>{{range .Outputs}}<div class="term__out"><span class="term__label">{{.Key}}</span>{{.Value}}</div>{{end}}{{if .ExitCode}}<div class="term__foot">exit {{.ExitCode}}</div>{{end}}</div>
{{if .Fields}}<dl class="kv">{{range .Fields}}<dt class="mono">{{.Key}}</dt><dd><div class="val">{{.Value}}</div></dd>{{end}}</dl>{{end}}
{{else}}{{if .Fields}}<div><h4>Input</h4><dl class="kv">{{range .Fields}}<dt class="mono">{{.Key}}</dt><dd><div class="val">{{.Value}}</div></dd>{{end}}</dl></div>{{end}}
{{if .Outputs}}<div><h4>Output</h4><dl class="kv">{{range .Outputs}}<dt class="mono">{{.Key}}</dt><dd><div class="val">{{.Value}}</div></dd>{{end}}{{if .ExitCode}}<dt class="mono">exit_code</dt><dd class="mono">{{.ExitCode}}</dd>{{end}}</dl></div>{{end}}{{end}}
{{if .Error}}<div><h4>Error</h4><p class="err">{{.Error}}</p></div>{{end}}
{{if .Lines}}<div><h4>In the session's change</h4><ul class="vlist mono">{{range .Lines}}<li>{{.}}</li>{{end}}</ul></div>{{end}}
{{if .Note}}<p class="faint">{{.Note}}</p>{{end}}
</div>{{end}}
</details>
{{end}}</div>{{else}}<p class="faint">No step was recorded.</p>{{end}}
</section>

{{if .Diff}}<section class="section" id="diff"><div class="section__head"><h2 class="section__title">Change</h2><span class="section__meta">{{if .DryRun}}a dry run: this was not pushed anywhere{{else}}what the session changed{{end}}; the left column links each changed line to the step that wrote it{{if .DiffCut}}; the diff is cut at 1 MiB{{end}}</span></div>
{{if .ProvenanceMissing}}<p class="faint">Which step wrote each block is not available: {{.ProvenanceMissing}}</p>{{end}}
{{range .Diff}}<div class="diff"><div class="diff__file"><span>{{.Name}}</span>{{if .Status}} <span class="tag tag--line">{{.Status}}</span>{{end}}<span class="diff__stat"><span class="diff__add-n">+{{.Added}}</span> <span class="diff__del-n">−{{.Removed}}</span></span></div>
<div class="diff__body"><table class="diff__table"><tbody>
{{range .Rows}}<tr class="diff__row--{{.Kind}}"><td class="diff__src">{{if .Step}}<a href="#step-{{.Step}}" title="{{.StepTitle}}">#{{.Step}}</a>{{else if .NoStep}}<span class="faint" title="Not written by a tool call: a kit's setup or a check of the goal critic">·</span>{{end}}</td>{{if eq .Kind "hunk" "meta"}}<td class="diff__ln"></td><td class="diff__ln"></td><td class="diff__sign"></td><td>{{.Text}}</td>{{else}}<td class="diff__ln">{{if .A}}{{.A}}{{end}}</td><td class="diff__ln">{{if .B}}{{.B}}{{end}}</td><td class="diff__sign">{{if eq .Kind "add"}}+{{else if eq .Kind "del"}}−{{end}}</td><td>{{.Text}}</td>{{end}}</tr>
{{end}}</tbody></table></div></div>
{{end}}</section>{{end}}

<footer class="foot"><p>Made by kōjō at {{date .Generated}}. Anyone with the link can read this page{{if not .Expires.IsZero}} until {{date .Expires}}{{end}}; an admin can revoke it.</p>
{{if .Dashboard}}<p>Maintainers: <a href="{{.Dashboard}}" rel="nofollow noopener noreferrer">open this session in the kōjō dashboard</a> (sign-in needed).</p>{{end}}</footer>
</main>
</body>
</html>
{{end}}`
