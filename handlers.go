package main

import (
	"bytes"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const songCacheMaxAge = 7 * 24 * time.Hour

type App struct {
	repo      *Repo
	tmpl      *template.Template
	maxUpload int64
}

func newApp(repo *Repo, maxUpload int64) (*App, error) {
	funcs := template.FuncMap{
		"fmtTime": fmtTime,
		"num":     func(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) },
		"round1":  func(f float64) string { return strconv.FormatFloat(math.Round(f*10)/10, 'f', -1, 64) },
		"add":     func(a, b int) int { return a + b },
		"asset":   func(name string) string { return "/static/" + name + "?v=" + assetVersion },
	}
	t, err := template.New("").Funcs(funcs).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	return &App{repo: repo, tmpl: t, maxUpload: maxUpload}, nil
}

func (a *App) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", a.index)
	mux.HandleFunc("POST /projects", a.createProject)
	mux.HandleFunc("GET /p/{pid}", a.showProject)
	mux.HandleFunc("PUT /p/{pid}/settings", a.updateSettings)
	mux.HandleFunc("DELETE /p/{pid}", a.deleteProject)
	mux.HandleFunc("POST /p/{pid}/upload", a.upload)
	mux.HandleFunc("POST /p/{pid}/reorder", a.reorder)
	mux.HandleFunc("GET /p/{pid}/entries/{eid}/edit", a.editEntry)
	mux.HandleFunc("PUT /p/{pid}/entries/{eid}", a.updateEntry)
	mux.HandleFunc("POST /p/{pid}/entries/{eid}/duplicate", a.duplicateEntry)
	mux.HandleFunc("DELETE /p/{pid}/entries/{eid}", a.deleteEntry)
	mux.HandleFunc("GET /p/{pid}/files/{fid}", a.serveFile)
}

// ---------------------------------------------------------------------------
// helpers

func fmtTime(sec float64) string {
	if sec < 0 || math.IsNaN(sec) {
		sec = 0
	}
	m := int(sec) / 60
	s := sec - float64(m*60)
	return fmt.Sprintf("%d:%04.1f", m, s)
}

func (a *App) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := a.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("template %s: %v", name, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (a *App) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	log.Printf("error: %v", err)
	http.Error(w, "Internal error", http.StatusInternalServerError)
}

type queueView struct {
	Project  *Project
	Flash    []string
	FlashOK  []string
	MaxBytes int64 // upload size limit per request (one file)
}

func (a *App) renderQueue(w http.ResponseWriter, p *Project, flashOK, flash []string) {
	a.render(w, "queue", queueView{Project: p, Flash: flash, FlashOK: flashOK})
}

func formFloat(r *http.Request, key string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(r.FormValue(key)), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

var fileIDRe = regexp.MustCompile(`^[a-f0-9]{16,64}$`)

// ---------------------------------------------------------------------------
// projects

func (a *App) index(w http.ResponseWriter, r *http.Request) {
	projects, err := a.repo.List(r.Context())
	if err != nil {
		a.fail(w, err)
		return
	}
	a.render(w, "index.html", map[string]any{"Projects": projects})
}

func (a *App) createProject(w http.ResponseWriter, r *http.Request) {
	p, err := a.repo.Create(r.Context(), r.FormValue("name"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// htmx never sees the headers of a 3xx (the browser follows it first), so
	// HX-Redirect has to go out on a 2xx.
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Redirect", "/p/"+p.ID)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/p/"+p.ID, http.StatusSeeOther)
}

func (a *App) showProject(w http.ResponseWriter, r *http.Request) {
	p, err := a.repo.Get(r.Context(), r.PathValue("pid"))
	if err != nil {
		a.fail(w, err)
		return
	}
	a.render(w, "project.html", queueView{Project: p, MaxBytes: a.maxUpload})
}

func (a *App) updateSettings(w http.ResponseWriter, r *http.Request) {
	p, err := a.repo.Update(r.Context(), r.PathValue("pid"), func(p *Project) error {
		if name := strings.TrimSpace(r.FormValue("name")); name != "" {
			p.Name = name
		}
		p.AutoPlay = r.FormValue("autoPlay") == "on"
		if r.Form.Has("fadeOut") {
			p.FadeOut = math.Min(math.Max(formFloat(r, "fadeOut"), 0), 30)
		}
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.render(w, "settings", p)
}

func (a *App) deleteProject(w http.ResponseWriter, r *http.Request) {
	if err := a.repo.Delete(r.Context(), r.PathValue("pid")); err != nil {
		a.fail(w, err)
		return
	}
	w.Header().Set("HX-Redirect", "/")
	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// songs

func (a *App) upload(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("pid")
	if _, err := a.repo.Get(r.Context(), pid); err != nil {
		a.fail(w, err)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, a.maxUpload)
	if err := r.ParseMultipartForm(32 << 20); err != nil {
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			http.Error(w, fmt.Sprintf("Upload too large (max %d MB)", a.maxUpload>>20), http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid upload", http.StatusBadRequest)
		return
	}
	defer r.MultipartForm.RemoveAll()

	var (
		added   []*File
		names   []string
		flash   []string
		flashOK []string
	)
	for _, fh := range r.MultipartForm.File["files"] {
		name := path.Base(strings.ReplaceAll(fh.Filename, "\\", "/"))
		if !strings.EqualFold(path.Ext(name), ".mp3") {
			flash = append(flash, fmt.Sprintf("%s: only .mp3 files are accepted", name))
			continue
		}
		f, err := fh.Open()
		if err != nil {
			flash = append(flash, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		dur, err := mp3Duration(f)
		if err != nil {
			f.Close()
			flash = append(flash, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		file := &File{ID: newID(12), OrigName: name, Size: fh.Size, Duration: dur, Uploaded: time.Now().UTC()}
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			err = a.repo.store.Put(r.Context(), fileKey(pid, file.ID), "audio/mpeg", f)
		}
		f.Close()
		if err != nil {
			log.Printf("upload %s: %v", name, err)
			flash = append(flash, fmt.Sprintf("%s: storage error", name))
			continue
		}
		added = append(added, file)
		names = append(names, strings.TrimSuffix(name, path.Ext(name)))
		flashOK = append(flashOK, fmt.Sprintf("Uploaded %s", name))
	}
	if len(added) == 0 && len(flash) == 0 {
		flash = append(flash, "No files selected")
	}

	p, err := a.repo.Update(r.Context(), pid, func(p *Project) error {
		for i, f := range added {
			p.Files[f.ID] = f
			p.Queue = append(p.Queue, &Entry{ID: newID(8), FileID: f.ID, Name: names[i], Volume: 100})
		}
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.renderQueue(w, p, flashOK, flash)
}

func (a *App) reorder(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	order := r.Form["order"]
	p, err := a.repo.Update(r.Context(), r.PathValue("pid"), func(p *Project) error {
		seen := map[string]bool{}
		var q []*Entry
		for _, id := range order {
			if e := p.Entry(id); e != nil && !seen[id] {
				seen[id] = true
				q = append(q, e)
			}
		}
		// keep anything the client did not know about (e.g. concurrent upload)
		for _, e := range p.Queue {
			if !seen[e.ID] {
				q = append(q, e)
			}
		}
		p.Queue = q
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.renderQueue(w, p, nil, nil)
}

type entryView struct {
	Project *Project
	Entry   *Entry
	File    *File
}

func (a *App) editEntry(w http.ResponseWriter, r *http.Request) {
	p, err := a.repo.Get(r.Context(), r.PathValue("pid"))
	if err != nil {
		a.fail(w, err)
		return
	}
	e := p.Entry(r.PathValue("eid"))
	if e == nil {
		a.fail(w, ErrNotFound)
		return
	}
	a.render(w, "edit", entryView{Project: p, Entry: e, File: p.File(e)})
}

func (a *App) updateEntry(w http.ResponseWriter, r *http.Request) {
	eid := r.PathValue("eid")
	p, err := a.repo.Update(r.Context(), r.PathValue("pid"), func(p *Project) error {
		e := p.Entry(eid)
		if e == nil {
			return ErrNotFound
		}
		e.Name = r.FormValue("name")
		e.Start = formFloat(r, "start")
		e.End = formFloat(r, "end")
		e.EaseIn = formFloat(r, "easeIn")
		e.EaseOut = formFloat(r, "easeOut")
		e.Volume = int(math.Round(formFloat(r, "volume")))
		e.normalize(p.File(e).Duration)
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.renderQueue(w, p, nil, nil)
}

func (a *App) duplicateEntry(w http.ResponseWriter, r *http.Request) {
	eid := r.PathValue("eid")
	p, err := a.repo.Update(r.Context(), r.PathValue("pid"), func(p *Project) error {
		i := p.entryIndex(eid)
		if i < 0 {
			return ErrNotFound
		}
		dup := *p.Queue[i] // same FileID: a reference, not a copy of the mp3
		dup.ID = newID(8)
		dup.Name += " (copy)"
		p.Queue = append(p.Queue[:i+1], append([]*Entry{&dup}, p.Queue[i+1:]...)...)
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	a.renderQueue(w, p, nil, nil)
}

func (a *App) deleteEntry(w http.ResponseWriter, r *http.Request) {
	pid, eid := r.PathValue("pid"), r.PathValue("eid")
	var orphan string
	p, err := a.repo.Update(r.Context(), pid, func(p *Project) error {
		i := p.entryIndex(eid)
		if i < 0 {
			return ErrNotFound
		}
		fid := p.Queue[i].FileID
		p.Queue = append(p.Queue[:i], p.Queue[i+1:]...)
		if p.fileRefs(fid) == 0 {
			delete(p.Files, fid)
			orphan = fid
		}
		return nil
	})
	if err != nil {
		a.fail(w, err)
		return
	}
	if orphan != "" {
		if err := a.repo.store.Delete(r.Context(), fileKey(pid, orphan)); err != nil {
			log.Printf("delete file %s/%s: %v", pid, orphan, err)
		}
	}
	a.renderQueue(w, p, nil, nil)
}

// serveFile streams an mp3. File ids are immutable, so clients may cache
// the response for a week.
func (a *App) serveFile(w http.ResponseWriter, r *http.Request) {
	pid, fid := r.PathValue("pid"), r.PathValue("fid")
	if !validIDRe.MatchString(pid) || !fileIDRe.MatchString(fid) {
		a.fail(w, ErrNotFound)
		return
	}
	obj, err := a.repo.store.Open(r.Context(), fileKey(pid, fid))
	if err != nil {
		a.fail(w, err)
		return
	}
	defer obj.Close()
	w.Header().Set("Content-Type", "audio/mpeg")
	w.Header().Set("Cache-Control", fmt.Sprintf("private, max-age=%d, immutable", int(songCacheMaxAge.Seconds())))
	w.Header().Set("ETag", `"`+fid+`"`)
	http.ServeContent(w, r, fid+".mp3", obj.ModTime, obj)
}
