package meron

import (
	"bytes"
	"context"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	wailsRuntime "meron/internal/desktopruntime"
)

type recordedEvent struct {
	name string
	data map[string]any
}

func newTestWebTransfers(t *testing.T) (*webTransferState, func() []recordedEvent) {
	t.Helper()
	root := t.TempDir()
	var mu sync.Mutex
	var events []recordedEvent
	s := newWebTransferState(func() string { return root }, func(name string, data any) {
		mu.Lock()
		defer mu.Unlock()
		events = append(events, recordedEvent{name, data.(map[string]any)})
	})
	return s, func() []recordedEvent {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedEvent(nil), events...)
	}
}

func TestWebSaveFileIsOfferedOnceTheCallIsDone(t *testing.T) {
	s, events := newTestWebTransfers(t)
	done := s.callStarted()
	path, err := s.saveFile(wailsRuntime.SaveDialogOptions{DefaultFilename: "../report.ics"})
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "report.ics" {
		t.Fatalf("path = %q, want a file named report.ics", path)
	}
	if err := os.WriteFile(path, []byte("BEGIN:VCALENDAR"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("offered before the call was done: %v", got)
	}
	done()

	got := events()
	if len(got) != 1 || got[0].name != webDownloadEvent || got[0].data["name"] != "report.ics" {
		t.Fatalf("events = %v, want one download of report.ics", got)
	}

	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, got[0].data["url"].(string), nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "BEGIN:VCALENDAR" {
		t.Fatalf("download = %d %q", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != `attachment; filename=report.ics` {
		t.Fatalf("Content-Disposition = %q", cd)
	}
}

func TestWebSaveFileWaitsForCallsRunningWhenHandedOut(t *testing.T) {
	s, events := newTestWebTransfers(t)
	other := s.callStarted()
	own := s.callStarted()
	path, _ := s.saveFile(wailsRuntime.SaveDialogOptions{DefaultFilename: "a.txt"})
	_ = os.WriteFile(path, []byte("a"), 0o600)
	own()
	if got := events(); len(got) != 0 {
		t.Fatalf("offered while an earlier call still runs: %v", got)
	}
	later := s.callStarted()
	other()
	later()
	if got := events(); len(got) != 1 {
		t.Fatalf("events = %v, want one download", got)
	}
}

func TestWebSaveFileNeverWrittenIsDropped(t *testing.T) {
	s, events := newTestWebTransfers(t)
	done := s.callStarted()
	path, _ := s.saveFile(wailsRuntime.SaveDialogOptions{DefaultFilename: "a.txt"})
	done()
	if got := events(); len(got) != 0 {
		t.Fatalf("events = %v, want none", got)
	}
	if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
		t.Fatalf("transfer folder left behind: %v", err)
	}
}

func TestWebDownloadUnknownTokenIsNotFound(t *testing.T) {
	s, _ := newTestWebTransfers(t)
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/transfer/download/nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestWebDownloadExpires(t *testing.T) {
	s, events := newTestWebTransfers(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	done := s.callStarted()
	path, _ := s.saveFile(wailsRuntime.SaveDialogOptions{DefaultFilename: "a.txt"})
	_ = os.WriteFile(path, []byte("a"), 0o600)
	done()
	now = now.Add(webDownloadTTL + time.Second)
	s.pruneExpired()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expired download still on disk: %v", err)
	}
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, events()[0].data["url"].(string), nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d", rec.Code)
	}
}

func uploadRequest(t *testing.T, url string, files map[string]string, cancel bool) *http.Request {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	for name, content := range files {
		part, _ := w.CreateFormFile("file", name)
		_, _ = io.WriteString(part, content)
	}
	if cancel {
		_ = w.WriteField("cancel", "")
	}
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, url, &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	return req
}

// pickAndAnswer starts a pick and answers it the way the browser would.
func pickAndAnswer(t *testing.T, s *webTransferState, events func() []recordedEvent, answer func(url string) int) ([]string, int) {
	t.Helper()
	type result struct{ paths []string }
	out := make(chan result, 1)
	go func() {
		paths, err := s.pickFiles(context.Background(), "Restore backup", []wailsRuntime.FileFilter{{Pattern: "*.json"}}, false, true)
		if err != nil {
			t.Error(err)
		}
		out <- result{paths}
	}()
	var pick recordedEvent
	for deadline := time.Now().Add(2 * time.Second); ; {
		if got := events(); len(got) > 0 {
			pick = got[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no pick event")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if pick.name != webPickEvent || pick.data["accept"] != ".json" || pick.data["multiple"] != true {
		t.Fatalf("pick event = %v", pick)
	}
	code := answer(pick.data["url"].(string))
	return (<-out).paths, code
}

func TestWebPickFilesReceivesUploads(t *testing.T) {
	s, events := newTestWebTransfers(t)
	paths, code := pickAndAnswer(t, s, events, func(url string) int {
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, uploadRequest(t, url, map[string]string{"../backup.json": "{}"}, false))
		return rec.Code
	})
	if code != http.StatusNoContent {
		t.Fatalf("upload code = %d", code)
	}
	if len(paths) != 1 || filepath.Base(paths[0]) != "backup.json" {
		t.Fatalf("paths = %v", paths)
	}
	if data, _ := os.ReadFile(paths[0]); string(data) != "{}" {
		t.Fatalf("content = %q", data)
	}
}

func TestWebPickFilesCancelled(t *testing.T) {
	s, events := newTestWebTransfers(t)
	paths, code := pickAndAnswer(t, s, events, func(url string) int {
		rec := httptest.NewRecorder()
		s.handler().ServeHTTP(rec, uploadRequest(t, url, nil, true))
		return rec.Code
	})
	if code != http.StatusNoContent || paths != nil {
		t.Fatalf("code = %d, paths = %v", code, paths)
	}
	if entries, _ := os.ReadDir(s.root()); len(entries) != 0 {
		t.Fatalf("cancelled pick left %d folders", len(entries))
	}
}

func TestWebUploadWithoutWaitingPickIsNotFound(t *testing.T) {
	s, _ := newTestWebTransfers(t)
	rec := httptest.NewRecorder()
	s.handler().ServeHTTP(rec, uploadRequest(t, "/transfer/upload/nope", map[string]string{"a": "a"}, false))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestWebAccept(t *testing.T) {
	cases := []struct {
		filters []wailsRuntime.FileFilter
		want    string
	}{
		{nil, ""},
		{[]wailsRuntime.FileFilter{{Pattern: "*.png;*.jpg"}}, ".png,.jpg"},
		{[]wailsRuntime.FileFilter{{Pattern: "*.ics"}, {Pattern: "*.*"}}, ""},
	}
	for _, c := range cases {
		if got := webAccept(c.filters); got != c.want {
			t.Errorf("webAccept(%v) = %q, want %q", c.filters, got, c.want)
		}
	}
}
