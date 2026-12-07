package transcode

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"homemedia/internal/model"
)

func TestTargetKbps(t *testing.T) {
	const hour = 3600.0
	mb := func(n int64) int64 { return n * 1000 * 1000 }
	tests := []struct {
		name string
		item model.Item
		want int
	}{
		{"no info", model.Item{Size: mb(1000)}, maxVideoKbps},
		{"zero duration", model.Item{Size: mb(1000), Info: &model.MediaInfo{}}, maxVideoKbps},
		{"low bitrate source floors", model.Item{Size: mb(225), Info: &model.MediaInfo{Duration: hour}}, minVideoKbps}, // 0.5 Mbps
		{"1.75 Mbps source doubles", model.Item{Size: mb(787), Info: &model.MediaInfo{Duration: hour}}, 3497},          // 1.749 Mbps
		{"high bitrate source caps", model.Item{Size: mb(9000), Info: &model.MediaInfo{Duration: hour}}, maxVideoKbps}, // 20 Mbps
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := targetKbps(tt.item); got != tt.want {
				t.Errorf("targetKbps = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestPlaylist(t *testing.T) {
	got := Playlist(14)
	want := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n" +
		"#EXTINF:6.000,\nseg00000.ts\n#EXTINF:6.000,\nseg00001.ts\n#EXTINF:2.000,\nseg00002.ts\n#EXT-X-ENDLIST\n"
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
	if SegmentCount(0) != 1 || SegmentCount(12) != 2 || SegmentCount(12.1) != 3 {
		t.Error("SegmentCount")
	}
	if !strings.Contains(Playlist(0), "#EXTINF:0.001,") {
		t.Error("zero duration must still yield a valid segment")
	}
}

func TestStaleSegments(t *testing.T) {
	names := []string{
		"seg00000.ts", "seg00005.ts", "seg00019.ts", "seg00020.ts", "seg00021.ts", "seg00030.ts",
		"seg00005.ts.tmp", "ff5.m3u8", "junk.ts",
	}
	tests := []struct {
		name       string
		lastReq    int
		keepBehind int
		want       []string
	}{
		{"keeps the window", 40, 20, []string{"seg00000.ts", "seg00005.ts", "seg00019.ts"}},
		{"boundary kept", 25, 20, []string{"seg00000.ts"}},
		{"nothing old enough", 10, 20, nil},
		{"zero request", 0, 20, nil},
		{"no window", 40, 0, []string{"seg00000.ts", "seg00005.ts", "seg00019.ts", "seg00020.ts", "seg00021.ts", "seg00030.ts"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := staleSegments(names, tt.lastReq, tt.keepBehind)
			if !slices.Equal(got, tt.want) {
				t.Errorf("staleSegments(%d, %d) = %v, want %v", tt.lastReq, tt.keepBehind, got, tt.want)
			}
		})
	}
}

func TestRunEnd(t *testing.T) {
	segs := func(ns ...int) []string {
		var names []string
		for _, n := range ns {
			names = append(names, SegmentName(n))
		}
		return names
	}
	tests := []struct {
		name  string
		names []string
		start int
		want  int
	}{
		{"empty", nil, 0, -1},
		{"only temp files", []string{"ff0.m3u8", "seg00000.ts.tmp"}, 0, -1},
		{"unbroken run", segs(0, 1, 2), 0, 2},
		{"start not finished yet", segs(4, 5), 3, 2},
		// A rewind from 604 to 505: the new ffmpeg has done 505-507, and
		// 580-610 are left over from before. Only 507 counts.
		{"leftovers past a gap are ignored", append(segs(505, 506, 507), segs(580, 590, 600, 610)...), 505, 507},
		{"run reaching the leftovers joins them", segs(10, 11, 12, 13), 10, 13},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := runEnd(tt.names, tt.start); got != tt.want {
				t.Errorf("runEnd(%v, %d) = %d, want %d", tt.names, tt.start, got, tt.want)
			}
		})
	}
}

func fixture(t *testing.T) model.Item {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg missing")
	}
	p, _ := filepath.Abs("../../testdata/fixtures/Movies/Direct.Movie.2020.1080p/Direct.Movie.2020.1080p.mp4")
	if _, err := os.Stat(p); err != nil {
		t.Skip("run testdata/gen.sh first")
	}
	return model.Item{ID: "fx", Path: p, Rel: "fx.mp4"}
}

func TestSegmentsAndSeek(t *testing.T) {
	item := fixture(t)
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.StopAll()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// Jump straight to segment 2 (a seek), then go back to 0 (restart).
	for _, n := range []int{2, 0, 1} {
		f, err := m.Segment(ctx, item, 0, n)
		if err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", f).Output()
		if err != nil || !strings.Contains(string(out), "video") {
			t.Fatalf("segment %d not playable: %v %s", n, err, out)
		}
	}
}

func TestSegmentHonoursContext(t *testing.T) {
	item := fixture(t)
	m, _ := NewManager(t.TempDir())
	defer m.StopAll()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := m.Segment(ctx, item, 0, 3); err == nil {
		t.Error("cancelled context must return an error")
	}
}

func TestThrottleFor(t *testing.T) {
	encode := &session{}
	// A copy stream with a keyframe every 6 s, so its numbers match encode's.
	copyS := &session{starts: make([]float64, 500)}
	for i := range copyS.starts {
		copyS.starts[i] = float64(6 * i)
	}
	tests := []struct {
		name          string
		s             *session
		produced, req int
		paused        bool
		want          throttle
	}{
		{"encode within the buffer runs", encode, 130, 100, false, keepRunning},
		{"encode past the buffer pauses", encode, 131, 100, false, pauseIt},
		{"copy past the buffer stops", copyS, 131, 100, false, stopIt},
		{"paused with plenty buffered stays paused", encode, 131, 105, true, keepRunning},
		{"paused resumes once the player is close", encode, 131, 111, true, resumeIt},
		{"paused resumes when asked past its end", encode, 131, 140, true, resumeIt},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.s.throttleFor(tt.produced, tt.req, tt.paused); got != tt.want {
				t.Errorf("throttleFor(%d, %d, %v) = %d, want %d", tt.produced, tt.req, tt.paused, got, tt.want)
			}
		})
	}
}

// A paused re-encode must carry on, in the same run, when a later segment is asked for.
func TestPausedRunResumesOnRequest(t *testing.T) {
	item := fixture(t)
	m, err := NewManager(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer m.StopAll()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	if _, err := m.Segment(ctx, item, 0, 0); err != nil {
		t.Fatal(err)
	}
	s, _ := m.session(item, 0, nil)
	s.mu.Lock()
	run := s.proc
	s.pauseLocked()
	paused := run != nil && run.paused
	s.mu.Unlock()
	if !paused {
		t.Skip("ffmpeg already finished the fixture; nothing to pause")
	}

	if _, err := m.Segment(ctx, item, 0, 2); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proc != nil && s.proc != run {
		t.Error("asking past a paused run started a new ffmpeg instead of resuming it")
	}
	if run.paused {
		t.Error("run still marked paused")
	}
}
