package session

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/USA-RedDragon/blikvm/blikvmd/internal/clock/clocktest"
	"github.com/goccy/go-yaml"
)

func TestSessions(t *testing.T) {
	now := time.Unix(1000, 0)
	s := New(time.Hour, 3*time.Hour)
	s.now = func() time.Time { return now }
	tok, sess := s.Create("admin", "h")
	if len(tok) < 40 {
		t.Fatal("weak tokens")
	}
	if got, ok := s.Get(tok); !ok || got != sess {
		t.Fatal("get failed")
	}
	if _, ok := s.Get(tok + "x"); ok {
		t.Fatal("wrong token accepted")
	}
	if _, ok := s.Get(""); ok {
		t.Fatal("empty token accepted")
	}
	now = now.Add(50 * time.Minute)
	if _, ok := s.Get(tok); !ok {
		t.Fatal("expired too early")
	}
	now = now.Add(50 * time.Minute)
	if _, ok := s.Get(tok); !ok {
		t.Fatal("idle timer not refreshed")
	}
	now = now.Add(61 * time.Minute)
	if _, ok := s.Get(tok); ok {
		t.Fatal("idle session not expired")
	}
	tok, _ = s.Create("admin", "h")
	for i := 0; i < 4; i++ {
		now = now.Add(50 * time.Minute)
		s.Get(tok)
	}
	if _, ok := s.Get(tok); ok {
		t.Fatal("absolute lifetime not enforced")
	}
	tok, _ = s.Create("admin", "h")
	s.Delete(tok)
	if _, ok := s.Get(tok); ok {
		t.Fatal("deleted session alive")
	}
	tok, _ = s.Create("ops", "h")
	s.DeleteUser("ops")
	if _, ok := s.Get(tok); ok {
		t.Fatal("DeleteUser left session")
	}
	s.Create("a", "h")
	now = now.Add(2 * time.Hour)
	s.Sweep()
	if s.Len() != 0 {
		t.Fatalf("sweep left %d", s.Len())
	}
}

func TestCredBinding(t *testing.T) {
	s := New(time.Hour, time.Hour)
	_, a := s.Create("x", "h")
	if !a.CredMatches("h") || a.CredMatches("other") || a.CredMatches("") {
		t.Fatal("cred binding")
	}
}

func TestSessionsPersist(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sessions.yaml")
	now := time.Unix(1000, 0)
	a := New(time.Hour, 3*time.Hour)
	a.now = func() time.Time { return now }
	if err := a.Persist(p, ""); err != nil {
		t.Fatal(err)
	}
	tok, _ := a.Create("admin", "hash1")
	old, _ := a.Create("admin", "hash1")
	gone, _ := a.Create("ops", "hash2")
	a.Delete(gone)
	raw, _ := os.ReadFile(p)
	if strings.Contains(string(raw), tok) || strings.Contains(string(raw), "hash1") {
		t.Fatal("token or password hash stored in the clear")
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	now = now.Add(50 * time.Minute)
	a.Get(tok)
	if err := a.Flush(); err != nil {
		t.Fatal(err)
	}

	now = now.Add(20 * time.Minute)
	b := New(time.Hour, 3*time.Hour)
	b.now = func() time.Time { return now }
	if err := b.Persist(p, ""); err != nil {
		t.Fatal(err)
	}
	got, ok := b.Get(tok)
	if !ok || got.User != "admin" || !got.CredMatches("hash1") || got.CredMatches("hash2") {
		t.Fatalf("restored session %+v %v", got, ok)
	}
	if _, ok := b.Get(old); ok {
		t.Fatal("idle-expired session restored")
	}
	if _, ok := b.Get(gone); ok {
		t.Fatal("deleted session restored")
	}
	now = now.Add(3 * time.Hour)
	c := New(time.Hour, 3*time.Hour)
	c.now = func() time.Time { return now }
	if err := c.Persist(p, ""); err != nil {
		t.Fatal(err)
	}
	if c.Len() != 0 {
		t.Fatal("expired sessions loaded")
	}
	if err := os.WriteFile(p, []byte("not: [yaml"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := New(time.Hour, time.Hour).Persist(p, ""); err == nil {
		t.Fatal("corrupt file accepted")
	}
}

func TestLoadedSessionIgnoresWallClockStep(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sessions.yaml")
	a := New(time.Hour, 3*time.Hour)
	if err := a.Persist(p, ""); err != nil {
		t.Fatal(err)
	}
	tok, _ := a.Create("admin", "hash1")
	b := New(time.Hour, 3*time.Hour)
	if err := b.Persist(p, ""); err != nil {
		t.Fatal(err)
	}
	b.now = func() time.Time { return clocktest.StepWall(time.Now(), 2*time.Hour) }
	if _, ok := b.Get(tok); !ok {
		t.Fatal("a 2 h step of the wall clock after a restart expired the session")
	}
}

func TestSessionsPersistLegacy(t *testing.T) {
	dir := t.TempDir()
	p, legacy := filepath.Join(dir, "sessions.yaml"), filepath.Join(dir, "sessions.json")
	now := time.Unix(1000, 0)
	a := New(time.Hour, 3*time.Hour)
	a.now = func() time.Time { return now }
	if err := a.Persist(legacy, ""); err != nil {
		t.Fatal(err)
	}
	tok, _ := a.Create("admin", "hash1")
	raw, _ := os.ReadFile(legacy)
	var stored map[string]storedSession
	if err := yaml.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	j, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, j, 0o600); err != nil {
		t.Fatal(err)
	}

	b := New(time.Hour, 3*time.Hour)
	b.now = func() time.Time { return now }
	if err := b.Persist(p, legacy); err != nil {
		t.Fatal(err)
	}
	if _, ok := b.Get(tok); !ok {
		t.Fatal("session from the JSON file lost")
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("JSON file kept")
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatal("YAML file not written", err)
	}

	os.Remove(p)
	if err := os.WriteFile(legacy, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := New(time.Hour, 3*time.Hour)
	if err := c.Persist(p, legacy); err == nil || c.Len() != 0 {
		t.Fatal("corrupt JSON file accepted", err)
	}
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("corrupt JSON file kept")
	}
	c.Create("admin", "hash1")
	if _, err := os.Stat(p); err != nil {
		t.Fatal("a store that started from a corrupt file does not save", err)
	}
}
