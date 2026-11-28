package blob

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newDir(t *testing.T) (*Dir, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "blobs")
	d, err := NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return d, root
}

func TestDirRoundTripAndOverwrite(t *testing.T) {
	d, _ := newDir(t)
	ctx := context.Background()
	if err := d.Put(ctx, "captures/a/b.jpg", "image/jpeg", []byte("one")); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Get(ctx, "captures/a/b.jpg"); err != nil || string(got) != "one" {
		t.Fatalf("got %q, %v", got, err)
	}
	if err := d.Put(ctx, "captures/a/b.jpg", "image/jpeg", []byte("two")); err != nil {
		t.Fatal(err)
	}
	if got, _ := d.Get(ctx, "captures/a/b.jpg"); string(got) != "two" {
		t.Fatalf("overwrite lost: %q", got)
	}
}

func TestDirMissingIsErrNotFound(t *testing.T) {
	d, _ := newDir(t)
	if _, err := d.Get(context.Background(), "nope/x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
	if err := d.Put(context.Background(), "dir/x", "", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Get(context.Background(), "dir"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a directory is not an object: %v", err)
	}
}

func TestDirRejectsKeysThatEscapeOrCollide(t *testing.T) {
	d, root := newDir(t)
	bad := []string{"", "/abs", "../x", "a/../../x", "a/./b", "a//b", "a\\b", "a\x00b", ".tmp-x", "a/.tmp-y", "a/..", strings.Repeat("k", 513)}
	for _, k := range bad {
		if err := d.Put(context.Background(), k, "", []byte("x")); err == nil {
			t.Errorf("Put accepted %q", k)
		}
		if _, err := d.Get(context.Background(), k); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Get(%q) = %v, want an invalid-key error", k, err)
		}
	}
	// Nothing was written outside, or inside, the root.
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("rejected keys left files behind: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "x")); err == nil {
		t.Fatal("a key escaped the root")
	}
}

func TestDirConcurrentWritersNeverExposePartialData(t *testing.T) {
	d, root := newDir(t)
	ctx := context.Background()
	a, b := bytes.Repeat([]byte("A"), 1<<20), bytes.Repeat([]byte("B"), 1<<20)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); _ = d.Put(ctx, "k", "", a) }()
		go func() { defer wg.Done(); _ = d.Put(ctx, "k", "", b) }()
	}
	for i := 0; i < 50; i++ {
		if got, err := d.Get(ctx, "k"); err == nil && !bytes.Equal(got, a) && !bytes.Equal(got, b) {
			t.Fatalf("read a torn object of %d bytes", len(got))
		}
	}
	wg.Wait()
	entries, _ := os.ReadDir(root)
	if len(entries) != 1 || entries[0].Name() != "k" {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestNewDirFailsFastWhenNotUsable(t *testing.T) {
	if _, err := NewDir(" "); err == nil {
		t.Error("empty dir accepted")
	}
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewDir(filepath.Join(file, "sub")); err == nil {
		t.Error("a path under a regular file was accepted")
	}
}

func TestDirHonoursCancelledContext(t *testing.T) {
	d, _ := newDir(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := d.Put(ctx, "k", "", []byte("x")); err == nil {
		t.Error("Put ignored a cancelled context")
	}
	if _, err := d.Get(ctx, "k"); err == nil {
		t.Error("Get ignored a cancelled context")
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestOpenChoosesExactlyOneStore(t *testing.T) {
	dir := t.TempDir()
	s3env := map[string]string{"S3_ENDPOINT": "http://x:9000", "S3_BUCKET": "b", "S3_ACCESS_KEY": "a", "S3_SECRET_KEY": "s"}

	if st, desc, err := Open(env(s3env), true); err != nil {
		t.Fatalf("s3 in production: %v", err)
	} else if s, ok := st.(*S3); !ok || s.Region != "us-east-1" || s.Bucket != "b" || !strings.HasPrefix(desc, "s3 ") {
		t.Fatalf("unexpected s3 store %#v (%s)", st, desc)
	}
	if st, _, err := Open(env(map[string]string{"S3_ENDPOINT": "https://acct.r2.cloudflarestorage.com", "S3_BUCKET": "b",
		"S3_ACCESS_KEY": "a", "S3_SECRET_KEY": "s", "S3_REGION": "auto"}), true); err != nil || st.(*S3).Region != "auto" {
		t.Fatalf("region override: %v", err)
	}
	if st, _, err := Open(env(map[string]string{"BLOB_DIR": dir}), false); err != nil {
		t.Fatalf("dir in development: %v", err)
	} else if _, ok := st.(*Dir); !ok {
		t.Fatalf("want *Dir, got %T", st)
	}

	failures := map[string]struct {
		env  map[string]string
		prod bool
	}{
		"nothing configured":     {map[string]string{}, false},
		"both configured":        {map[string]string{"BLOB_DIR": dir, "S3_ENDPOINT": "http://x:9000"}, false},
		"dir in production":      {map[string]string{"BLOB_DIR": dir}, true},
		"s3 without credentials": {map[string]string{"S3_ENDPOINT": "http://x:9000", "S3_BUCKET": "b"}, false},
		"s3 endpoint not a url":  {map[string]string{"S3_ENDPOINT": "minio:9000", "S3_BUCKET": "b", "S3_ACCESS_KEY": "a", "S3_SECRET_KEY": "s"}, false},
	}
	for name, f := range failures {
		if _, _, err := Open(env(f.env), f.prod); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}
