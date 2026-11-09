package web

import (
	"io"
	"net/http"
	"testing"
	"time"
)

func TestStalledUploadIsCut(t *testing.T) {
	e := newEnv(t, true)
	e.s.uploadIdle = 200 * time.Millisecond
	csrf := e.login(t)
	pr, pw := io.Pipe()
	defer pw.Close()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, e.srv.URL+"/api/msd/images/slow.iso", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 1 << 20
	req.Header.Set("X-CSRF-Token", csrf)
	go func() {
		if resp, err := e.c.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	if _, err := pw.Write(make([]byte, 1000)); err != nil {
		t.Fatal(err)
	}
	waitFor := func(what string, ok func([]string) bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !ok(e.s.d.MSD.State().Uploading) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: uploading %v", what, e.s.d.MSD.State().Uploading)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor("upload did not start", func(u []string) bool { return len(u) == 1 })
	waitFor("a stalled upload is not cut", func(u []string) bool { return len(u) == 0 })
}
