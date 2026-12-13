package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Project is a named song queue. It is stored as a single JSON document at
// projects/<id>/project.json; uploaded mp3 files live under
// projects/<id>/files/<fileID>.mp3.
type Project struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Created  time.Time `json:"created"`
	AutoPlay bool      `json:"autoPlay"`
	// FadeOut is the ease-out in seconds used when a song is stopped with the
	// Stop button. A song that ends by itself uses only its own ease in / out.
	FadeOut float64          `json:"fadeOut"`
	Files   map[string]*File `json:"files"`
	Queue   []*Entry         `json:"queue"`
}

// File is an uploaded mp3. Several queue entries may reference one file.
type File struct {
	ID       string    `json:"id"`
	OrigName string    `json:"origName"`
	Size     int64     `json:"size"`
	Duration float64   `json:"duration"` // seconds
	Uploaded time.Time `json:"uploaded"`
}

// Entry is one item of the queue: a reference to a file plus playback settings.
type Entry struct {
	ID      string  `json:"id"`
	FileID  string  `json:"fileId"`
	Name    string  `json:"name"`
	Start   float64 `json:"start"`   // seconds
	End     float64 `json:"end"`     // seconds, 0 = end of file
	EaseIn  float64 `json:"easeIn"`  // seconds
	EaseOut float64 `json:"easeOut"` // seconds
	Volume  int     `json:"volume"`  // percent, 100 = unchanged, max 200
}

func (p *Project) File(e *Entry) *File {
	if f := p.Files[e.FileID]; f != nil {
		return f
	}
	return &File{}
}

func (p *Project) Entry(id string) *Entry {
	for _, e := range p.Queue {
		if e.ID == id {
			return e
		}
	}
	return nil
}

func (p *Project) entryIndex(id string) int {
	for i, e := range p.Queue {
		if e.ID == id {
			return i
		}
	}
	return -1
}

// fileRefs counts how many entries reference fileID.
func (p *Project) fileRefs(fileID string) int {
	n := 0
	for _, e := range p.Queue {
		if e.FileID == fileID {
			n++
		}
	}
	return n
}

// EffectiveEnd returns the end time of an entry, defaulting to file duration.
func (p *Project) EffectiveEnd(e *Entry) float64 {
	d := p.File(e).Duration
	if e.End <= 0 || (d > 0 && e.End > d) {
		return d
	}
	return e.End
}

// normalize clamps an entry's settings into a sane range.
func (e *Entry) normalize(duration float64) {
	clamp := func(v, lo, hi float64) float64 {
		if v < lo {
			return lo
		}
		if hi > 0 && v > hi {
			return hi
		}
		return v
	}
	e.Name = strings.TrimSpace(e.Name)
	if e.Name == "" {
		e.Name = "Untitled"
	}
	e.Start = clamp(e.Start, 0, duration)
	e.End = clamp(e.End, 0, duration)
	if duration > 0 && e.End >= duration-0.05 {
		e.End = 0 // means "to the end"
	}
	if e.End > 0 && e.End <= e.Start {
		e.End = 0
	}
	e.EaseIn = clamp(e.EaseIn, 0, 60)
	e.EaseOut = clamp(e.EaseOut, 0, 60)
	if e.Volume < 0 {
		e.Volume = 0
	}
	if e.Volume > 200 {
		e.Volume = 200
	}
}

func newID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(s string) string {
	s = slugRe.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if len(s) > 40 {
		s = strings.Trim(s[:40], "-")
	}
	return s
}

var validIDRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// ---------------------------------------------------------------------------

// Repo loads and saves projects. Modifications are serialized per project
// with an in-process lock, so run a single instance of the server.
type Repo struct {
	store Storage
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func NewRepo(store Storage) *Repo {
	return &Repo{store: store, locks: map[string]*sync.Mutex{}}
}

func projectKey(id string) string    { return "projects/" + id + "/project.json" }
func fileKey(pid, fid string) string { return "projects/" + pid + "/files/" + fid + ".mp3" }
func projectPrefix(id string) string { return "projects/" + id + "/" }

func (r *Repo) lock(id string) func() {
	r.mu.Lock()
	l := r.locks[id]
	if l == nil {
		l = &sync.Mutex{}
		r.locks[id] = l
	}
	r.mu.Unlock()
	l.Lock()
	return l.Unlock
}

func (r *Repo) Get(ctx context.Context, id string) (*Project, error) {
	if !validIDRe.MatchString(id) {
		return nil, ErrNotFound
	}
	b, err := r.store.Get(ctx, projectKey(id))
	if err != nil {
		return nil, err
	}
	var p Project
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, err
	}
	if p.Files == nil {
		p.Files = map[string]*File{}
	}
	return &p, nil
}

func (r *Repo) save(ctx context.Context, p *Project) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return r.store.Put(ctx, projectKey(p.ID), "application/json", bytes.NewReader(b))
}

// Update loads a project, applies fn and saves the result while holding
// the project's lock.
func (r *Repo) Update(ctx context.Context, id string, fn func(p *Project) error) (*Project, error) {
	defer r.lock(id)()
	p, err := r.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := fn(p); err != nil {
		return nil, err
	}
	return p, r.save(ctx, p)
}

// Create makes a new project with an id derived from its name.
func (r *Repo) Create(ctx context.Context, name string) (*Project, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("name is required")
	}
	base := slugify(name)
	if base == "" {
		base = "project"
	}
	for i := 0; i < 10; i++ {
		id := base
		if i > 0 {
			id = base + "-" + newID(2)
		}
		unlock := r.lock(id)
		_, err := r.Get(ctx, id)
		if errors.Is(err, ErrNotFound) {
			p := &Project{ID: id, Name: name, Created: time.Now().UTC(), AutoPlay: true, Files: map[string]*File{}}
			err = r.save(ctx, p)
			unlock()
			return p, err
		}
		unlock()
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("could not allocate project id")
}

func (r *Repo) List(ctx context.Context) ([]*Project, error) {
	ids, err := r.store.ListDirs(ctx, "projects/")
	if err != nil {
		return nil, err
	}
	var out []*Project
	for _, id := range ids {
		p, err := r.Get(ctx, id)
		if err != nil {
			continue
		}
		out = append(out, p)
	}
	return out, nil
}

func (r *Repo) Delete(ctx context.Context, id string) error {
	if !validIDRe.MatchString(id) {
		return ErrNotFound
	}
	defer r.lock(id)()
	return r.store.DeletePrefix(ctx, projectPrefix(id))
}
