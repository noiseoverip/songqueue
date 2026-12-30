package main

import (
	"bytes"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTestMode(t *testing.T) {
	t.Setenv("MODE", "test")
	t.Setenv("AUTH_USERS", "")
	t.Setenv("K_SERVICE", "")
	t.Setenv("PORT", "9999")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.TestMode || cfg.Addr != "127.0.0.1:9999" {
		t.Fatalf("want test mode on localhost, got %+v", cfg)
	}

	var user string
	h := testAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { user, _, _ = r.BasicAuth() }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	if user != testUser {
		t.Fatalf("user = %q, want %q", user, testUser)
	}

	t.Setenv("K_SERVICE", "songqueue")
	if _, err := loadConfig(); err == nil {
		t.Error("MODE=test must be refused on Cloud Run")
	}
	t.Setenv("K_SERVICE", "")
	t.Setenv("MODE", "prod")
	if _, err := loadConfig(); err == nil {
		t.Error("unknown MODE must be refused")
	}
}

func TestParseUsers(t *testing.T) {
	u, err := parseUsers(" alice:secret , bob:pa:ss ,")
	if err != nil {
		t.Fatal(err)
	}
	if u["alice"] != "secret" || u["bob"] != "pa:ss" || len(u) != 2 {
		t.Fatalf("unexpected users: %v", u)
	}
	for _, bad := range []string{"", "alice", "alice:", ":pw"} {
		if _, err := parseUsers(bad); err == nil {
			t.Errorf("parseUsers(%q) should fail", bad)
		}
	}
}

func TestMP3DurationRejectsGarbage(t *testing.T) {
	junk := make([]byte, 64<<10)
	_, _ = rand.Read(junk)
	if _, err := mp3Duration(bytes.NewReader(junk)); err == nil {
		t.Fatal("random bytes accepted as mp3")
	}
	if _, err := mp3Duration(bytes.NewReader([]byte("ID3\x04\x00\x00\x00\x00\x00\x05hello"))); err == nil {
		t.Fatal("tag-only file accepted as mp3")
	}
}

func TestEntryNormalize(t *testing.T) {
	e := &Entry{Name: "  ", Start: -3, End: 500, EaseIn: 99, EaseOut: -1, Volume: 900}
	e.normalize(200)
	if e.Name != "Untitled" || e.Start != 0 || e.End != 0 || e.EaseIn != 60 || e.EaseOut != 0 || e.Volume != 200 {
		t.Fatalf("unexpected: %+v", e)
	}
	e = &Entry{Name: "x", Start: 50, End: 40, Volume: 100}
	e.normalize(200)
	if e.End != 0 {
		t.Fatalf("end before start should reset to 0, got %v", e.End)
	}
}

func TestSlugify(t *testing.T) {
	if got := slugify("  Saturday Party!! 2026 "); got != "saturday-party-2026" {
		t.Fatal(got)
	}
}

func TestCreateProjectRedirect(t *testing.T) {
	store, err := newLocalStorage(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app, err := newApp(NewRepo(store), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	app.routes(mux)
	post := func(name string, htmx bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/projects", strings.NewReader("name="+name))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if htmx {
			r.Header.Set("HX-Request", "true")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w
	}
	// htmx only honours HX-Redirect on a 2xx response
	if w := post("one", true); w.Code != http.StatusNoContent || w.Header().Get("HX-Redirect") != "/p/one" {
		t.Fatalf("htmx: got %d %v", w.Code, w.Header())
	}
	if w := post("two", false); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/p/two" {
		t.Fatalf("plain form: got %d %v", w.Code, w.Header())
	}
}
