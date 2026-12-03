package report

import (
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	// userinfo is the user and password part of a URL. A sandbox's proxy
	// settings carry its proxy token that way (http://<id>:<token>@proxy),
	// and a command that prints its environment prints them.
	userinfo = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]{0,20}://)[^\s/?#@"'<>]{1,256}@`)
	// placeholder is what a sandbox sees instead of a credential: the
	// credential's name follows the prefix (sandbox.Placeholder).
	placeholder = regexp.MustCompile(`kojo-placeholder-[A-Za-z0-9._:/-]+`)
)

// scrub removes from text a sandbox printed what could name or open a
// credential: the user and password of URLs, and the names in credential
// placeholders. Credentials themselves never reach a sandbox.
func scrub(s string) string {
	s = userinfo.ReplaceAllString(s, "${1}[redacted]@")
	return placeholder.ReplaceAllString(s, "kojo-placeholder-[redacted]")
}

// clip cuts s to at most n bytes at a character boundary, keeping its start
// and its end, and says how much it left out.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	head, tail := n*2/3, n/3
	for head > 0 && !utf8.RuneStart(s[head]) {
		head--
	}
	start := len(s) - tail
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[:head] + "\n… " + strconv.Itoa(start-head) + " bytes not shown …\n" + s[start:]
}

// oneLine is s on one line, cut to n bytes.
func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
