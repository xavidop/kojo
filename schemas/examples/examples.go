// Package examples holds the example kojo.yaml files of the configuration
// reference. They are files, not strings in the generator, so that the tests
// of this package can load each one with the real loader: an example that
// stops being valid fails `go test`, and `make schema` copies them into the
// docs as they are.
//
// A file starts with its caption: a comment that ends at the first blank
// line. The reference page shows the caption as a paragraph and the rest of
// the file as the example.
package examples

import (
	"embed"
	"fmt"
	"path"
	"sort"
	"strings"
)

//go:embed *.yaml sections/*.yaml
var files embed.FS

// Example is one example file.
type Example struct {
	// File is the path of the file in this directory.
	File string
	// Title is the heading of a complete example. Section snippets have none.
	Title string
	// Caption says what the example sets up. It may use Markdown.
	Caption string
	// YAML is the example as the docs show it: the file without its caption.
	YAML string
}

// deployments are the complete files, in the order the page shows them.
var deployments = []struct{ file, title string }{
	{"kojo.sbx.yaml", "Single VM with Docker Sandboxes"},
	{"kojo.k8s.yaml", "Kubernetes with Agent Sandbox"},
}

// Deployments returns the complete kojo.yaml examples, one per supported
// deployment.
func Deployments() ([]Example, error) {
	var out []Example
	for _, d := range deployments {
		e, err := load(d.file)
		if err != nil {
			return nil, err
		}
		e.Title = d.title
		out = append(out, e)
	}
	return out, nil
}

// Sections returns the snippets of sections/ by the top-level key of
// kojo.yaml they illustrate. sections/<key>.yaml comes first, then
// sections/<key>.<variant>.yaml in name order.
func Sections() (map[string][]Example, error) {
	entries, err := files.ReadDir("sections")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	key := func(name string) string { k, _, _ := strings.Cut(name, "."); return k }
	sort.Slice(names, func(i, j int) bool {
		if ki, kj := key(names[i]), key(names[j]); ki != kj {
			return ki < kj
		}
		// "sandbox.yaml" before "sandbox.k8s.yaml".
		if bi, bj := strings.Count(names[i], ".") == 1, strings.Count(names[j], ".") == 1; bi != bj {
			return bi
		}
		return names[i] < names[j]
	})
	out := map[string][]Example{}
	for _, name := range names {
		e, err := load(path.Join("sections", name))
		if err != nil {
			return nil, err
		}
		out[key(name)] = append(out[key(name)], e)
	}
	return out, nil
}

func load(file string) (Example, error) {
	raw, err := files.ReadFile(file)
	if err != nil {
		return Example{}, err
	}
	caption, body, ok := strings.Cut(string(raw), "\n\n")
	if !ok {
		return Example{}, fmt.Errorf("examples: %s has no blank line after its caption", file)
	}
	var words []string
	for _, line := range strings.Split(caption, "\n") {
		if !strings.HasPrefix(line, "#") {
			return Example{}, fmt.Errorf("examples: %s must start with a caption comment, then a blank line", file)
		}
		if text := strings.TrimSpace(strings.TrimPrefix(line, "#")); text != "" {
			words = append(words, text)
		}
	}
	if len(words) == 0 || strings.TrimSpace(body) == "" {
		return Example{}, fmt.Errorf("examples: %s needs a caption and an example", file)
	}
	return Example{File: file, Caption: strings.Join(words, " "), YAML: strings.Trim(body, "\n") + "\n"}, nil
}
