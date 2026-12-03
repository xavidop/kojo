package fake

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"time"
)

// memFile is one entry of an in-memory sandbox's file tree.
type memFile struct {
	data    []byte
	mode    fs.FileMode
	dir     bool
	link    string
	modTime time.Time
}

// mkdirAll creates p and its parents. The caller holds Driver.mu.
func (b *box) mkdirAll(p string) {
	for p = path.Clean(p); ; p = path.Dir(p) {
		if f, ok := b.files[p]; !ok || !f.dir {
			b.files[p] = &memFile{dir: true, mode: 0o755, modTime: time.Now()}
		}
		if p == "/" || p == "." {
			return
		}
	}
}

// CopyIn extracts a tar stream into the directory dst, creating it.
func (b *box) CopyIn(ctx context.Context, dst string, r io.Reader) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := b.alive(); err != nil {
		return err
	}
	dst = b.abs(dst)
	if b.d.local {
		return b.copyInLocal(dst, r)
	}
	// Read the whole archive first: a broken stream changes nothing.
	type entry struct {
		name string
		file *memFile
	}
	var entries []entry
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("fake: read tar: %w", err)
		}
		name, err := entryPath(dst, hdr.Name)
		if err != nil {
			return err
		}
		f := &memFile{mode: fs.FileMode(hdr.Mode).Perm(), modTime: hdr.ModTime}
		switch hdr.Typeflag {
		case tar.TypeDir:
			f.dir = true
		case tar.TypeReg:
			if f.data, err = io.ReadAll(tr); err != nil {
				return fmt.Errorf("fake: read tar: %w", err)
			}
		case tar.TypeSymlink:
			f.link = hdr.Linkname
		default:
			continue
		}
		entries = append(entries, entry{name, f})
	}
	b.d.mu.Lock()
	defer b.d.mu.Unlock()
	b.mkdirAll(dst)
	for _, e := range entries {
		if e.file.dir {
			b.mkdirAll(e.name)
			b.files[e.name].mode = e.file.mode
			continue
		}
		b.mkdirAll(path.Dir(e.name))
		b.files[e.name] = e.file
	}
	return nil
}

// entryPath joins a tar entry name under dst and refuses names that leave
// it.
func entryPath(dst, name string) (string, error) {
	clean := path.Clean("/" + name)
	if slices.Contains(strings.Split(path.Clean(name), "/"), "..") {
		return "", fmt.Errorf("fake: tar entry %q leaves the destination", name)
	}
	return path.Join(dst, clean), nil
}

// CopyOut returns a tar stream of the file or directory src, with entry
// names relative to src's parent. A missing src is an error that wraps
// fs.ErrNotExist.
func (b *box) CopyOut(ctx context.Context, src string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.alive(); err != nil {
		return nil, err
	}
	src = b.abs(src)
	if b.d.local {
		return b.copyOutLocal(src)
	}
	b.d.mu.Lock()
	defer b.d.mu.Unlock()
	root, ok := b.files[src]
	if !ok {
		return nil, &os.PathError{Op: "copy out", Path: src, Err: os.ErrNotExist}
	}
	names := []string{src}
	if root.dir {
		prefix := strings.TrimSuffix(src, "/") + "/"
		for name := range b.files {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
			}
		}
		slices.Sort(names)
	}
	parent := path.Dir(src)
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range names {
		f := b.files[name]
		rel := strings.TrimPrefix(strings.TrimPrefix(name, parent), "/")
		if rel == "" {
			rel = "."
		}
		hdr := &tar.Header{Name: rel, Mode: int64(f.mode.Perm()), ModTime: f.modTime}
		switch {
		case f.dir:
			hdr.Typeflag, hdr.Name = tar.TypeDir, rel+"/"
		case f.link != "":
			hdr.Typeflag, hdr.Linkname = tar.TypeSymlink, f.link
		default:
			hdr.Typeflag, hdr.Size = tar.TypeReg, int64(len(f.data))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return nil, fmt.Errorf("fake: write tar: %w", err)
		}
		if hdr.Typeflag == tar.TypeReg {
			if _, err := tw.Write(f.data); err != nil {
				return nil, fmt.Errorf("fake: write tar: %w", err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		return nil, fmt.Errorf("fake: write tar: %w", err)
	}
	return io.NopCloser(&buf), nil
}
