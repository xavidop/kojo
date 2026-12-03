package proxy

import "testing"

func TestReadOnlyRequest(t *testing.T) {
	cases := []struct {
		method, path string
		want         bool
	}{
		{"GET", "/acme/api.git/info/refs", true},
		{"HEAD", "/api/v4/projects/1", true},
		{"OPTIONS", "/", true},
		{"POST", "/acme/api.git/git-upload-pack", true},   // fetch and clone
		{"POST", "/acme/api.git/git-receive-pack", false}, // push
		{"POST", "/api/v4/projects/1/repository/commits", false},
		{"POST", "/api/graphql", false},
		{"PUT", "/api/v1/repos/acme/api/contents/x", false},
		{"PATCH", "/repos/acme/api/pulls/1", false},
		{"DELETE", "/repos/acme/api/git/refs/heads/main", false},
		{"POST", "/git-upload-pack/../git-receive-pack", false},
	}
	for _, c := range cases {
		if got := readOnlyRequest(c.method, c.path); got != c.want {
			t.Errorf("readOnlyRequest(%s %s) = %v, want %v", c.method, c.path, got, c.want)
		}
	}
}
