package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"google.golang.org/api/iterator"
)

// ErrNotFound is returned by a Storage when an object does not exist.
var ErrNotFound = errors.New("not found")

// Object is an opened stored object that supports seeking, so it can be
// served with http.ServeContent (range requests).
type Object struct {
	io.ReadSeekCloser
	Size    int64
	ModTime time.Time
}

// Storage is a minimal blob store. Keys are slash separated paths.
type Storage interface {
	Put(ctx context.Context, key, contentType string, r io.Reader) error
	Get(ctx context.Context, key string) ([]byte, error)
	Open(ctx context.Context, key string) (*Object, error)
	Delete(ctx context.Context, key string) error
	DeletePrefix(ctx context.Context, prefix string) error
	// ListDirs returns the immediate "sub directories" under prefix.
	ListDirs(ctx context.Context, prefix string) ([]string, error)
}

// ---------------------------------------------------------------------------
// Google Cloud Storage

type gcsStorage struct {
	bucket *storage.BucketHandle
	prefix string
}

func newGCSStorage(ctx context.Context, bucket, prefix string) (*gcsStorage, error) {
	client, err := storage.NewClient(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs client: %w", err)
	}
	if prefix != "" && !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	return &gcsStorage{bucket: client.Bucket(bucket), prefix: prefix}, nil
}

func (s *gcsStorage) obj(key string) *storage.ObjectHandle {
	return s.bucket.Object(s.prefix + key)
}

func (s *gcsStorage) Put(ctx context.Context, key, contentType string, r io.Reader) error {
	w := s.obj(key).NewWriter(ctx)
	w.ContentType = contentType
	if _, err := io.Copy(w, r); err != nil {
		_ = w.Close()
		return err
	}
	return w.Close()
}

func (s *gcsStorage) Get(ctx context.Context, key string) ([]byte, error) {
	r, err := s.obj(key).NewReader(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func (s *gcsStorage) Open(ctx context.Context, key string) (*Object, error) {
	attrs, err := s.obj(key).Attrs(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	rs := &gcsReadSeeker{ctx: ctx, obj: s.obj(key).Generation(attrs.Generation), size: attrs.Size}
	return &Object{ReadSeekCloser: rs, Size: attrs.Size, ModTime: attrs.Updated}, nil
}

func (s *gcsStorage) Delete(ctx context.Context, key string) error {
	err := s.obj(key).Delete(ctx)
	if errors.Is(err, storage.ErrObjectNotExist) {
		return nil
	}
	return err
}

func (s *gcsStorage) DeletePrefix(ctx context.Context, prefix string) error {
	it := s.bucket.Objects(ctx, &storage.Query{Prefix: s.prefix + prefix})
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := s.bucket.Object(attrs.Name).Delete(ctx); err != nil && !errors.Is(err, storage.ErrObjectNotExist) {
			return err
		}
	}
}

func (s *gcsStorage) ListDirs(ctx context.Context, prefix string) ([]string, error) {
	full := s.prefix + prefix
	it := s.bucket.Objects(ctx, &storage.Query{Prefix: full, Delimiter: "/"})
	var dirs []string
	for {
		attrs, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, err
		}
		if attrs.Prefix != "" {
			dirs = append(dirs, strings.TrimSuffix(strings.TrimPrefix(attrs.Prefix, full), "/"))
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// gcsReadSeeker lazily opens range readers so http.ServeContent can serve
// byte ranges straight from GCS.
type gcsReadSeeker struct {
	ctx  context.Context
	obj  *storage.ObjectHandle
	size int64
	off  int64
	r    *storage.Reader
}

func (g *gcsReadSeeker) Read(p []byte) (int, error) {
	if g.off >= g.size {
		return 0, io.EOF
	}
	if g.r == nil {
		r, err := g.obj.NewRangeReader(g.ctx, g.off, -1)
		if err != nil {
			return 0, err
		}
		g.r = r
	}
	n, err := g.r.Read(p)
	g.off += int64(n)
	return n, err
}

func (g *gcsReadSeeker) Seek(offset int64, whence int) (int64, error) {
	var abs int64
	switch whence {
	case io.SeekStart:
		abs = offset
	case io.SeekCurrent:
		abs = g.off + offset
	case io.SeekEnd:
		abs = g.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if abs < 0 {
		return 0, errors.New("negative position")
	}
	if abs != g.off && g.r != nil {
		_ = g.r.Close()
		g.r = nil
	}
	g.off = abs
	return abs, nil
}

func (g *gcsReadSeeker) Close() error {
	if g.r != nil {
		return g.r.Close()
	}
	return nil
}

// ---------------------------------------------------------------------------
// Local filesystem (development only)

type localStorage struct{ root string }

func newLocalStorage(root string) (*localStorage, error) {
	if err := os.MkdirAll(root, 0o755); err != nil {
		return nil, err
	}
	return &localStorage{root: root}, nil
}

func (s *localStorage) path(key string) string {
	return filepath.Join(s.root, filepath.FromSlash(key))
}

func (s *localStorage) Put(_ context.Context, key, _ string, r io.Reader) error {
	p := s.path(key)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := io.Copy(tmp, r); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func (s *localStorage) Get(_ context.Context, key string) ([]byte, error) {
	b, err := os.ReadFile(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

func (s *localStorage) Open(_ context.Context, key string) (*Object, error) {
	f, err := os.Open(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Object{ReadSeekCloser: f, Size: st.Size(), ModTime: st.ModTime()}, nil
}

func (s *localStorage) Delete(_ context.Context, key string) error {
	err := os.Remove(s.path(key))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *localStorage) DeletePrefix(_ context.Context, prefix string) error {
	return os.RemoveAll(s.path(strings.TrimSuffix(prefix, "/")))
}

func (s *localStorage) ListDirs(_ context.Context, prefix string) ([]string, error) {
	entries, err := os.ReadDir(s.path(prefix))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}
