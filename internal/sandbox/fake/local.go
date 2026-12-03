package fake

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/xavidop/kojo/internal/sandbox"
)

// A local sandbox is a directory:
//
//	<root>/<id>/sandbox.json   what Get needs to find it again
//	<root>/<id>/fs/            the sandbox's "/": /workspace is fs/workspace
const (
	metaFile = "sandbox.json"
	fsDir    = "fs"
)

// localWaitDelay is how long Exec waits for a killed command's pipes.
const localWaitDelay = 2 * time.Second

// hostPath maps an absolute sandbox path to the host. The mapping is
// lexical: it keeps a path inside the sandbox directory, and it does nothing
// about what a command does once it runs.
func (b *box) hostPath(p string) string {
	return filepath.Join(b.dir, fsDir, filepath.FromSlash(path.Clean("/"+p)))
}

func (b *box) writeMeta() error {
	data, err := json.MarshalIndent(b.meta, "", "  ")
	if err != nil {
		return fmt.Errorf("fake: encode sandbox metadata: %w", err)
	}
	if err := os.WriteFile(filepath.Join(b.dir, metaFile), data, 0o600); err != nil {
		return fmt.Errorf("fake: write sandbox metadata: %w", err)
	}
	return nil
}

// execLocal runs the command on the host, in the sandbox directory. Only
// the working directory is mapped: a command that names /workspace itself
// gets the host's /workspace.
func (b *box) execLocal(ctx context.Context, req sandbox.ExecRequest) (sandbox.ExecResult, error) {
	argv := req.Argv()
	if len(argv) == 0 || argv[0] == "" {
		return sandbox.ExecResult{}, errors.New("fake: empty command")
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = sandbox.DefaultExecTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(runCtx, argv[0], argv[1:]...)
	cmd.Dir = b.hostPath(b.abs(req.Dir))
	cmd.Env = b.localEnv(req.Env)
	cmd.Stdin = req.Stdin
	stdout, stderr := newCapBuffer(req.MaxOutput), newCapBuffer(req.MaxOutput)
	cmd.Stdout = io.MultiWriter(stdout, lenient(req.Stdout))
	cmd.Stderr = io.MultiWriter(stderr, lenient(req.Stderr))
	cmd.WaitDelay = localWaitDelay
	ownProcessGroup(cmd)

	start := time.Now()
	err := cmd.Run()
	res := sandbox.ExecResult{Stdout: stdout.String(), Stderr: stderr.String(), Duration: time.Since(start)}
	switch {
	case ctx.Err() != nil:
		return res, ctx.Err()
	case errors.Is(runCtx.Err(), context.DeadlineExceeded):
		res.ExitCode, res.TimedOut = 124, true
		return res, nil
	case err == nil:
		return res, nil
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		res.ExitCode = exitCode(exit.ProcessState)
		return res, nil
	}
	missing := errors.Is(err, exec.ErrNotFound) ||
		(errors.Is(err, fs.ErrNotExist) && cmd.Process == nil && dirExists(cmd.Dir))
	if missing {
		res.ExitCode = 127
		res.Stderr = fmt.Sprintf("fake: %s: command not found\n", argv[0])
		return res, nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// The command exited; a child it left behind held the pipes.
		res.ExitCode = exitCode(cmd.ProcessState)
		return res, nil
	}
	return res, fmt.Errorf("fake: run %s: %w", argv[0], err)
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// localEnv is the environment of a local command: a small base that keeps
// the developer's own configuration (git identity, credentials helpers) out,
// then the sandbox's environment, then the request's.
func (b *box) localEnv(extra map[string]string) []string {
	env := map[string]string{
		"PATH":            os.Getenv("PATH"),
		"HOME":            b.hostPath("/home"),
		"TMPDIR":          b.hostPath("/tmp"),
		"KOJO_SANDBOX_ID": b.meta.ID,
		"KOJO_WORKSPACE":  b.hostPath(b.meta.Workspace),
	}
	for _, src := range []map[string]string{b.meta.Env, extra} {
		for k, v := range src {
			env[k] = v
		}
	}
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// copyInLocal extracts a tar stream under dst. Entries are written through
// an os.Root, so neither a ".." name nor a symlink in the archive can place
// a file outside dst.
func (b *box) copyInLocal(dst string, r io.Reader) error {
	host := b.hostPath(dst)
	if err := os.MkdirAll(host, 0o755); err != nil {
		return fmt.Errorf("fake: create %s: %w", dst, err)
	}
	root, err := os.OpenRoot(host)
	if err != nil {
		return fmt.Errorf("fake: open %s: %w", dst, err)
	}
	defer func() { _ = root.Close() }()

	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("fake: read tar: %w", err)
		}
		if slices.Contains(strings.Split(path.Clean(hdr.Name), "/"), "..") {
			return fmt.Errorf("fake: tar entry %q leaves the destination", hdr.Name)
		}
		name := filepath.FromSlash(strings.TrimPrefix(path.Clean("/"+hdr.Name), "/"))
		if name == "" {
			continue
		}
		mode := fs.FileMode(hdr.Mode).Perm()
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, mode|0o700); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
		case tar.TypeReg:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode|0o600)
			if err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
			_, copyErr := io.Copy(f, tr)
			closeErr := f.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
			if err := root.Chmod(name, mode|0o600); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
		case tar.TypeSymlink:
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
			_ = root.Remove(name)
			if err := root.Symlink(hdr.Linkname, name); err != nil {
				return fmt.Errorf("fake: extract %s: %w", hdr.Name, err)
			}
		}
	}
}

// copyOutLocal streams src as a tar whose names are relative to src's
// parent.
func (b *box) copyOutLocal(src string) (io.ReadCloser, error) {
	host := b.hostPath(src)
	if _, err := os.Lstat(host); err != nil {
		return nil, &os.PathError{Op: "copy out", Path: src, Err: unwrapPathError(err)}
	}
	parent := filepath.Dir(host)
	pr, pw := io.Pipe()
	go func() {
		tw := tar.NewWriter(pw)
		err := filepath.WalkDir(host, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			link := ""
			if info.Mode()&fs.ModeSymlink != 0 {
				if link, err = os.Readlink(p); err != nil {
					return err
				}
			} else if !info.IsDir() && !info.Mode().IsRegular() {
				return nil
			}
			hdr, err := tar.FileInfoHeader(info, link)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(parent, p)
			if err != nil {
				return err
			}
			hdr.Name = filepath.ToSlash(rel)
			if info.IsDir() {
				hdr.Name += "/"
			}
			hdr.Uname, hdr.Gname = "", ""
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			return errors.Join(err, f.Close())
		})
		_ = pw.CloseWithError(errors.Join(err, tw.Close()))
	}()
	return pr, nil
}

func unwrapPathError(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
