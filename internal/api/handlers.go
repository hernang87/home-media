package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"homemedia/internal/logbuf"
	"homemedia/internal/model"
	"homemedia/internal/subs"
	"homemedia/internal/transcode"
)

// fileTypes maps file extensions to the Content-Type served for them.
var fileTypes = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8", ".json": "application/json",
	".svg": "image/svg+xml", ".png": "image/png", ".jpg": "image/jpeg", ".ico": "image/x-icon",
	".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/mp4", ".mkv": "video/x-matroska", ".webm": "video/webm", ".avi": "video/x-msvideo", ".ts": "video/mp2t",
}

var (
	reID    = regexp.MustCompile(`^\w+$`)
	reArtID = regexp.MustCompile(`^[\w-]+$`)
	reDigit = regexp.MustCompile(`^[0-9]+$`)
)

// handlers holds the dependencies of the route handlers.
type handlers struct {
	d    Deps
	subs *subs.Cache

	segMu   sync.Mutex
	lastSeg time.Time // when the last segment request came in
}

// newMux registers the built-in routes, then the Extra routes.
func newMux(d Deps) *http.ServeMux {
	h := &handlers{d: d, subs: &subs.Cache{}}
	if d.Config != nil {
		h.subs.Dir = d.Config.SubDir
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/info", h.info)
	mux.HandleFunc("GET /api/library", h.library)
	mux.HandleFunc("GET /api/status", h.status)
	mux.HandleFunc("POST /api/scan", h.scan)
	mux.HandleFunc("POST /api/progress", h.progress)
	mux.HandleFunc("GET /api/logs", h.logs)
	mux.HandleFunc("GET /api/settings", h.settings)
	mux.HandleFunc("POST /api/settings", h.updateSettings)
	mux.HandleFunc("GET /art/{id}/{kind}", h.art)
	mux.HandleFunc("GET /file/{id}", h.file)
	mux.HandleFunc("GET /hls/{id}/{audio}/index.m3u8", h.playlist)
	mux.HandleFunc("GET /hls/{id}/{audio}/{seg}", h.segment)
	mux.HandleFunc("GET /hls/{id}/{audio}/copy/index.m3u8", h.copyPlaylist)
	mux.HandleFunc("GET /hls/{id}/{audio}/copy/{seg}", h.copySegment)
	mux.HandleFunc("GET /sub/{id}/{subfile}", h.subtitle)
	if d.Extra != nil {
		d.Extra(mux)
	}
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeText writes msg; it keeps a Content-Type the handler already set.
func writeText(w http.ResponseWriter, status int, msg string) {
	if w.Header().Get("Content-Type") == "" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	w.WriteHeader(status)
	_, _ = io.WriteString(w, msg)
}

func notFound(w http.ResponseWriter) { writeText(w, http.StatusNotFound, "Not found") }

// parseDigits accepts only ASCII digits.
func parseDigits(s string) (int, bool) {
	if !reDigit.MatchString(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	return n, err == nil
}

// openRegular opens path and rejects anything that is not a regular file.
func openRegular(path string) (*os.File, os.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		if err == nil {
			err = errors.New("not a regular file")
		}
		return nil, nil, err
	}
	return f, fi, nil
}

// serveFile writes a file with Range support (via http.ServeContent) and the given headers.
func serveFile(w http.ResponseWriter, r *http.Request, f *os.File, fi os.FileInfo, contentType, cacheControl string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// decodeBody reads a JSON body. An empty body decodes to the zero value.
func decodeBody(r *http.Request, v any) error {
	err := json.NewDecoder(r.Body).Decode(v)
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func (h *handlers) info(w http.ResponseWriter, r *http.Request) {
	info := h.d.Info
	if h.d.Addr != nil {
		info.LAN, info.Base = h.d.Addr()
	}
	if h.d.Settings != nil {
		info.TMDB = h.d.Settings.Settings().TMDBKeySet // the key can change while we run
	}
	writeJSON(w, http.StatusOK, info)
}

func (h *handlers) library(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.d.Lib.Snapshot())
}

func (h *handlers) status(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.d.Lib.Status())
}

func (h *handlers) scan(w http.ResponseWriter, r *http.Request) {
	_, refresh := r.URL.Query()["refresh"]
	go func() {
		if err := h.d.Lib.Scan(context.Background(), refresh); err != nil {
			slog.Error("library scan failed", "err", err)
		}
	}()
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

type progressRequest struct {
	ID       string  `json:"id"`
	Position float64 `json:"position"`
	Duration float64 `json:"duration"`
	Watched  *bool   `json:"watched"`
}

func (h *handlers) progress(w http.ResponseWriter, r *http.Request) {
	var req progressRequest
	if err := decodeBody(r, &req); err != nil {
		writeText(w, http.StatusBadRequest, "Bad request")
		return
	}
	if _, ok := h.d.Lib.Get(req.ID); !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown item"})
		return
	}
	if req.Watched != nil {
		h.d.Lib.MarkWatched(req.ID, *req.Watched)
	} else {
		h.d.Lib.SetProgress(req.ID, req.Position, req.Duration)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (h *handlers) art(w http.ResponseWriter, r *http.Request) {
	id, kind := r.PathValue("id"), r.PathValue("kind")
	if h.d.Config == nil || !reArtID.MatchString(id) || (kind != "poster" && kind != "backdrop") {
		notFound(w)
		return
	}
	// Items without a poster fall back to their video frame.
	f, fi, err := openRegular(filepath.Join(h.d.Config.ArtDir, id+"."+kind+".jpg"))
	if err != nil {
		f, fi, err = openRegular(filepath.Join(h.d.Config.ArtDir, id+".backdrop.jpg"))
	}
	if err != nil {
		notFound(w)
		return
	}
	defer f.Close()
	serveFile(w, r, f, fi, "image/jpeg", "public, max-age=86400")
}

func (h *handlers) file(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	item, ok := h.lookup(id)
	if !ok {
		notFound(w)
		return
	}
	f, fi, err := openRegular(item.Path)
	if err != nil {
		notFound(w)
		return
	}
	defer f.Close()
	ctype := fileTypes[strings.ToLower(filepath.Ext(item.Path))]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	serveFile(w, r, f, fi, ctype, "no-cache")
}

// lookup returns the item for a well-formed id that is in the library.
func (h *handlers) lookup(id string) (model.Item, bool) {
	if !reID.MatchString(id) {
		return model.Item{}, false
	}
	return h.d.Lib.Get(id)
}

// validAudio reports whether audio names a track of item. An item without
// audio tracks has one implicit track, 0, when ffmpeg maps "0:a:0?".
func validAudio(item model.Item, audio int) bool {
	if len(item.Info.Audio) == 0 {
		return audio == 0
	}
	return audio < len(item.Info.Audio)
}

// hlsItem returns the item and audio track an /hls/ request names.
func (h *handlers) hlsItem(r *http.Request) (model.Item, int, bool) {
	audio, ok := parseDigits(r.PathValue("audio"))
	if !ok {
		return model.Item{}, 0, false
	}
	item, ok := h.lookup(r.PathValue("id"))
	if !ok || item.Info == nil || !validAudio(item, audio) {
		return model.Item{}, 0, false
	}
	return item, audio, true
}

func writePlaylist(w http.ResponseWriter, playlist string) {
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-cache")
	writeText(w, http.StatusOK, playlist)
}

func (h *handlers) playlist(w http.ResponseWriter, r *http.Request) {
	item, _, ok := h.hlsItem(r)
	if !ok {
		notFound(w)
		return
	}
	writePlaylist(w, transcode.Playlist(item.Info.Duration))
}

func (h *handlers) copyPlaylist(w http.ResponseWriter, r *http.Request) {
	item, _, ok := h.hlsItem(r)
	if !ok {
		notFound(w)
		return
	}
	playlist, ok := h.d.TX.CopyPlaylist(r.Context(), item)
	if !ok {
		notFound(w)
		return
	}
	writePlaylist(w, playlist)
}

func (h *handlers) segment(w http.ResponseWriter, r *http.Request) {
	h.serveSegment(w, r, func(item model.Item, n int) bool { return n < transcode.SegmentCount(item.Info.Duration) }, h.d.TX.Segment)
}

func (h *handlers) copySegment(w http.ResponseWriter, r *http.Request) {
	h.serveSegment(w, r, nil, h.d.TX.CopySegment)
}

// serveSegment answers a segment request with what produce returns. inRange,
// when given, rejects segment numbers before produce is called.
func (h *handlers) serveSegment(w http.ResponseWriter, r *http.Request, inRange func(model.Item, int) bool,
	produce func(ctx context.Context, item model.Item, audio, n int) (string, error)) {
	n, ok := transcode.ParseSegmentName(r.PathValue("seg"))
	if !ok {
		notFound(w)
		return
	}
	item, audio, ok := h.hlsItem(r)
	if !ok || (inRange != nil && !inRange(item, n)) {
		notFound(w)
		return
	}
	began := time.Now()
	path, err := produce(r.Context(), item, audio, n)
	waited := time.Since(began)
	if r.Context().Err() != nil {
		return // client went away; nothing to write
	}
	if errors.Is(err, transcode.ErrNoSegment) {
		notFound(w)
		return
	}
	if err != nil {
		slog.Warn("segment failed", "item", item.Rel, "audio", audio, "seg", n, "err", err)
		writeText(w, http.StatusServiceUnavailable, "Transcode failed")
		return
	}
	f, fi, err := openRegular(path)
	if err != nil {
		notFound(w)
		return
	}
	defer f.Close()
	sent := time.Now()
	serveFile(w, r, f, fi, "video/mp2t", "public, max-age=3600")
	logSegment(item.Rel, n, fi.Size(), waited, time.Since(sent), h.gapSince(began))
}

// gapSince returns the time since the previous segment request, and records now.
func (h *handlers) gapSince(now time.Time) time.Duration {
	h.segMu.Lock()
	defer h.segMu.Unlock()
	var gap time.Duration
	if !h.lastSeg.IsZero() {
		gap = now.Sub(h.lastSeg)
	}
	h.lastSeg = now
	return gap
}

// logSegment logs one served segment: how long the player waited for it to be
// produced, how long it took to send, and the effective link speed.
func logSegment(rel string, n int, size int64, waited, sending, gap time.Duration) {
	mbps := 0.0
	if sending > 0 {
		mbps = float64(size) * 8 / sending.Seconds() / 1e6
	}
	slog.Info("segment served", "item", rel, "seg", n, "kb", size/1024,
		"waitMs", waited.Milliseconds(), "sendMs", sending.Milliseconds(),
		"mbps", math.Round(mbps*10)/10, "gapMs", gap.Milliseconds())
}

func (h *handlers) subtitle(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutSuffix(r.PathValue("subfile"), ".vtt")
	if !ok || !reID.MatchString(name) {
		notFound(w)
		return
	}
	item, ok := h.lookup(r.PathValue("id"))
	if !ok {
		notFound(w)
		return
	}
	var track *model.SubTrack
	for i := range item.Subs {
		if item.Subs[i].ID == name {
			track = &item.Subs[i]
			break
		}
	}
	if track == nil {
		notFound(w)
		return
	}
	vtt, err := h.subs.Load(item.ID, item.Path, *track)
	if err != nil {
		slog.Error("subtitle conversion failed", "item", item.Rel, "sub", track.ID, "err", err)
		writeText(w, http.StatusInternalServerError, "Subtitle conversion failed")
		return
	}
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	writeText(w, http.StatusOK, vtt)
}

// logs returns the recent server log entries newer than ?after=<seq>.
func (h *handlers) logs(w http.ResponseWriter, r *http.Request) {
	entries, last := []logbuf.Entry{}, 0
	if h.d.Logs != nil {
		after, _ := strconv.Atoi(r.URL.Query().Get("after"))
		entries = append(entries, h.d.Logs.After(after)...)
		last = h.d.Logs.Last()
	}
	// last lets a client notice a server restart (the sequence starts over).
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "last": last})
}
