package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// maxObject caps what Get returns, matching the S3 store.
const maxObject = 32 << 20

// tmpPrefix marks in-flight writes; keys may not use it, so a reader never sees a half-written file.
const tmpPrefix = ".tmp-"

// Dir is a Store on a local directory, for development and CI: no extra service to run or pull, and it
// survives restarts. Writes are atomic (temp file, fsync, rename). It is refused in production, where
// the S3 store (Cloudflare R2) is used; see Open.
type Dir struct{ root string }

// NewDir creates root if needed and proves it is writable now, so a bad mount fails at start, not on the
// first seller photo.
func NewDir(root string) (*Dir, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("blob: directory is empty")
	}
	root = filepath.Clean(root)
	if err := os.MkdirAll(root, 0o750); err != nil {
		return nil, fmt.Errorf("blob: create %s: %w", root, err)
	}
	probe, err := os.CreateTemp(root, tmpPrefix+"probe-*")
	if err != nil {
		return nil, fmt.Errorf("blob: %s is not writable: %w", root, err)
	}
	name := probe.Name()
	_ = probe.Close()
	if err := os.Remove(name); err != nil {
		return nil, fmt.Errorf("blob: %s is not writable: %w", root, err)
	}
	return &Dir{root: root}, nil
}

// file maps a key to a path inside root, rejecting anything that could leave it.
func (d *Dir) file(key string) (string, error) {
	if key == "" || len(key) > 512 || strings.ContainsAny(key, "\\\x00") || path.Clean(key) != key || strings.HasPrefix(key, "/") {
		return "", fmt.Errorf("blob: invalid key %q", key)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == ".." || strings.HasPrefix(seg, tmpPrefix) {
			return "", fmt.Errorf("blob: invalid key %q", key)
		}
	}
	return filepath.Join(d.root, filepath.FromSlash(key)), nil
}

func (d *Dir) Put(ctx context.Context, key, _ string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	dst, err := d.file(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), tmpPrefix+"*")
	if err != nil {
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	tmpName := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	if err := os.Chmod(tmpName, 0o640); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("blob put %q: %w", key, err)
	}
	return nil
}

func (d *Dir) Get(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	src, err := d.file(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("blob get %q: %w", key, err)
	}
	defer f.Close()
	if st, err := f.Stat(); err != nil || st.IsDir() {
		return nil, ErrNotFound
	}
	return io.ReadAll(io.LimitReader(f, maxObject))
}
