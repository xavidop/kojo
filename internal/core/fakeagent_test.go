package core_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

// fakeagentDir holds the test/fakeagent binary, built at most once per run
// of the package's tests and removed when they end.
var (
	fakeagentOnce sync.Once
	fakeagentDir  string
	fakeagentBin  string
	fakeagentErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if fakeagentDir != "" {
		_ = os.RemoveAll(fakeagentDir)
	}
	os.Exit(code)
}

// fakeagent returns the path of the test/fakeagent binary, built for the
// host: the fake local driver runs it as a program in a sandbox.
func fakeagent(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not on PATH: test/fakeagent cannot be built, so this test did not run")
	}
	fakeagentOnce.Do(func() {
		dir, err := os.MkdirTemp("", "core-fakeagent-")
		if err != nil {
			fakeagentErr = err
			return
		}
		fakeagentDir = dir
		bin := filepath.Join(dir, "fakeagent")
		out, err := exec.Command("go", "build", "-o", bin, "github.com/xavidop/kojo/test/fakeagent").CombinedOutput()
		if err != nil {
			fakeagentErr = fmt.Errorf("build test/fakeagent: %w\n%s", err, out)
			return
		}
		fakeagentBin = bin
	})
	if fakeagentErr != nil {
		t.Fatal(fakeagentErr)
	}
	return fakeagentBin
}
