package meron

import (
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	wailsRuntime "meron/internal/desktopruntime"
)

// The web version runs on a server, so the native file dialogs would open on
// the server's screen, if anywhere. Instead, a save dialog hands out a file in
// a private folder on the server; once the command that asked for it is done
// writing, the browser is told to download it. An open dialog asks the browser
// to show its own file chooser and waits for the chosen files to be uploaded.
// Files travel as plain HTTP requests, streamed to and from disk.

const (
	webTransferPath = "/transfer/"
	// How long a file that is ready to download stays available.
	webDownloadTTL = time.Hour
	// How long a command waits for the browser to pick files.
	webPickTimeout = 15 * time.Minute
	// The most one upload may carry.
	webMaxUploadBytes = 2 << 30

	webDownloadEvent = "web.download"
	webPickEvent     = "web.pickFiles"
)

type webDownload struct {
	path     string
	name     string
	ownsDir  bool  // the folder holding path is the transfer's own, to delete with it
	waitFor  int64 // command calls started up to here must finish first
	offered  bool
	expireAt time.Time
}

type webPick struct {
	dir    string
	result chan []string // nil when the browser cancelled
}

type webTransferState struct {
	mu        sync.Mutex
	root      func() string
	emit      func(name string, data any)
	now       func() time.Time
	lastCall  int64
	inflight  map[int64]struct{}
	downloads map[string]*webDownload
	picks     map[string]*webPick
	// Folders of uploaded files, kept for a while after the pick: a command
	// may need the same file again (a backup that turns out to need a
	// passphrase is read a second time).
	uploads map[string]time.Time
}

var webTransfers = newWebTransferState(
	func() string { return filepath.Join(appCacheDir(), "web-transfer") },
	func(name string, data any) { wailsRuntime.EventsEmit(context.Background(), name, data) },
)

func newWebTransferState(root func() string, emit func(string, any)) *webTransferState {
	return &webTransferState{
		root: root, emit: emit, now: time.Now,
		inflight:  map[int64]struct{}{},
		downloads: map[string]*webDownload{},
		picks:     map[string]*webPick{},
		uploads:   map[string]time.Time{},
	}
}

// callStarted marks a command call as running; the returned function marks it
// done. Downloads wait for the calls that were running when their file was
// handed out, as one of them is the call writing it.
func (s *webTransferState) callStarted() func() {
	s.mu.Lock()
	s.lastCall++
	id := s.lastCall
	s.inflight[id] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.inflight, id)
		ready := s.readyDownloadsLocked()
		s.mu.Unlock()
		for _, offer := range ready {
			s.emit(webDownloadEvent, offer)
		}
	}
}

func (s *webTransferState) readyDownloadsLocked() []map[string]any {
	var ready []map[string]any
	for token, d := range s.downloads {
		if d.offered || s.runningUpToLocked(d.waitFor) {
			continue
		}
		if info, err := os.Stat(d.path); err != nil || !info.Mode().IsRegular() {
			// The command was cancelled or failed before writing anything.
			s.removeDownloadLocked(token)
			continue
		}
		d.offered = true
		d.expireAt = s.now().Add(webDownloadTTL)
		ready = append(ready, map[string]any{"url": webTransferPath + "download/" + token, "name": d.name})
	}
	return ready
}

func (s *webTransferState) runningUpToLocked(id int64) bool {
	for call := range s.inflight {
		if call <= id {
			return true
		}
	}
	return false
}

func (s *webTransferState) removeDownloadLocked(token string) {
	d := s.downloads[token]
	delete(s.downloads, token)
	if d != nil && d.ownsDir {
		_ = os.RemoveAll(filepath.Dir(d.path))
	}
}

// newTransferDir makes a private folder for one transfer.
func (s *webTransferState) newTransferDir() (string, string, error) {
	token := randomBase64URL(18)
	dir := filepath.Join(s.root(), token)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", "", err
	}
	return token, dir, nil
}

// saveFile stands in for the save dialog: it returns where the command should
// write the file, which the browser downloads once the command is done.
func (s *webTransferState) saveFile(options wailsRuntime.SaveDialogOptions) (string, error) {
	s.pruneExpired()
	token, dir, err := s.newTransferDir()
	if err != nil {
		return "", err
	}
	name := safeFilename(options.DefaultFilename)
	if options.DefaultFilename == "" {
		name = "download"
	}
	path := filepath.Join(dir, name)
	s.mu.Lock()
	s.downloads[token] = &webDownload{path: path, name: name, ownsDir: true, waitFor: s.lastCall}
	s.mu.Unlock()
	return path, nil
}

// offerFile lets the browser download a file that is already complete, in
// place of opening it with another app on the server.
func (s *webTransferState) offerFile(path string) {
	s.pruneExpired()
	token := randomBase64URL(18)
	name := filepath.Base(path)
	s.mu.Lock()
	s.downloads[token] = &webDownload{path: path, name: name, offered: true, expireAt: s.now().Add(webDownloadTTL)}
	s.mu.Unlock()
	s.emit(webDownloadEvent, map[string]any{"url": webTransferPath + "download/" + token, "name": name})
}

// pickFiles stands in for the open dialog: the browser shows its file chooser
// and uploads the chosen files, whose paths on the server come back here. No
// paths and no error means the user cancelled.
func (s *webTransferState) pickFiles(ctx context.Context, title string, filters []wailsRuntime.FileFilter, imagesOnly, multiple bool) ([]string, error) {
	s.pruneExpired()
	token, dir, err := s.newTransferDir()
	if err != nil {
		return nil, err
	}
	pick := &webPick{dir: dir, result: make(chan []string, 1)}
	s.mu.Lock()
	s.picks[token] = pick
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.picks, token)
		s.mu.Unlock()
	}()

	accept := webAccept(filters)
	if imagesOnly {
		accept = "image/*"
	}
	s.emit(webPickEvent, map[string]any{
		"url": webTransferPath + "upload/" + token, "title": title, "accept": accept, "multiple": multiple,
	})

	if ctx == nil {
		ctx = context.Background()
	}
	timer := time.NewTimer(webPickTimeout)
	defer timer.Stop()
	var paths []string
	select {
	case paths = <-pick.result:
	case <-timer.C:
	case <-ctx.Done():
	}
	if len(paths) == 0 {
		_ = os.RemoveAll(dir)
		return nil, nil
	}
	s.mu.Lock()
	s.uploads[dir] = s.now().Add(webDownloadTTL)
	s.mu.Unlock()
	return paths, nil
}

// webAccept turns dialog filters ("*.png;*.jpg") into the browser's accept
// list (".png,.jpg"). A filter that matches everything accepts everything.
func webAccept(filters []wailsRuntime.FileFilter) string {
	var accept []string
	for _, filter := range filters {
		for _, pattern := range strings.Split(filter.Pattern, ";") {
			pattern = strings.TrimSpace(pattern)
			ext, ok := strings.CutPrefix(pattern, "*.")
			if !ok || ext == "" || ext == "*" {
				return ""
			}
			accept = append(accept, "."+ext)
		}
	}
	return strings.Join(accept, ",")
}

// pruneExpired deletes downloads nobody fetched in time, and uploads no
// command needs any more.
func (s *webTransferState) pruneExpired() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for token, d := range s.downloads {
		if d.offered && now.After(d.expireAt) {
			s.removeDownloadLocked(token)
		}
	}
	for dir, expireAt := range s.uploads {
		if now.After(expireAt) {
			_ = os.RemoveAll(dir)
			delete(s.uploads, dir)
		}
	}
}

// cleanStaleTransfers deletes whatever a previous run left behind.
func (s *webTransferState) cleanStaleTransfers() {
	_ = os.RemoveAll(s.root())
}

func (s *webTransferState) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rest := strings.TrimPrefix(r.URL.Path, webTransferPath)
		kind, token, _ := strings.Cut(rest, "/")
		switch {
		case kind == "download" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			s.serveDownload(w, r, token)
		case kind == "upload" && r.Method == http.MethodPost:
			s.receiveUpload(w, r, token)
		default:
			http.NotFound(w, r)
		}
	})
}

func (s *webTransferState) serveDownload(w http.ResponseWriter, r *http.Request, token string) {
	s.mu.Lock()
	d := s.downloads[token]
	s.mu.Unlock()
	if d == nil || !d.offered {
		http.NotFound(w, r)
		return
	}
	file, err := os.Open(d.path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": d.name}))
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", info.ModTime(), file)
}

// receiveUpload takes the files the browser picked for a waiting command, as
// multipart form parts named "file", or an empty "cancel" part. Each file is
// streamed to disk as it arrives.
func (s *webTransferState) receiveUpload(w http.ResponseWriter, r *http.Request, token string) {
	s.mu.Lock()
	pick := s.picks[token]
	s.mu.Unlock()
	if pick == nil {
		http.NotFound(w, r)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, webMaxUploadBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	var paths []string
	cancelled := false
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch part.FormName() {
		case "cancel":
			cancelled = true
		case "file":
			path, err := storeUploadedPart(pick.dir, len(paths), part)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			paths = append(paths, path)
		}
		_ = part.Close()
	}
	if cancelled {
		paths = nil
	} else if len(paths) == 0 {
		http.Error(w, "no files", http.StatusBadRequest)
		return
	}
	select {
	case pick.result <- paths:
		w.WriteHeader(http.StatusNoContent)
	default:
		http.Error(w, "already answered", http.StatusConflict)
	}
}

// storeUploadedPart writes one uploaded file into its own numbered folder, so
// files of the same name don't overwrite each other and each keeps its name.
func storeUploadedPart(dir string, index int, part *multipart.Part) (string, error) {
	name := "upload"
	if part.FileName() != "" {
		name = safeFilename(part.FileName())
	}
	fileDir := filepath.Join(dir, fmt.Sprint(index))
	if err := os.MkdirAll(fileDir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(fileDir, name)
	out, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, part); err != nil {
		_ = out.Close()
		return "", err
	}
	return path, out.Close()
}

// The dialog functions below replace the native ones in the web version.

func webOpenFileDialog(ctx context.Context, options wailsRuntime.OpenDialogOptions) (string, error) {
	paths, err := webTransfers.pickFiles(ctx, options.Title, options.Filters, false, false)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

func webSaveFileDialog(options wailsRuntime.SaveDialogOptions) (string, error) {
	return webTransfers.saveFile(options)
}

var errNoWebDirectoryChooser = errors.New("choosing a folder isn't available in the web version")
