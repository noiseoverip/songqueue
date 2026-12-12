package main

import (
	"bytes"
	"crypto/rand"
	"testing"
)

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
