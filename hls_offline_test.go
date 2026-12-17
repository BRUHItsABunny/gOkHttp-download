package gokhttp_download

import (
	"context"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// makeHLS writes a six second stream with FFmpeg and returns its folder.
func makeHLS(t *testing.T, args ...string) string {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg is not installed")
	}
	dir := t.TempDir()
	all := []string{"-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=160x120:rate=10:duration=6",
		"-f", "lavfi", "-i", "sine=duration=6", "-c:v", "libx264", "-g", "10", "-pix_fmt", "yuv420p", "-c:a", "aac",
		"-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod"}
	cmd := exec.Command("ffmpeg", append(all, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v\n%s", err, out)
	}
	// FFmpeg also lists the audio as a variant of its own. It would win from the tiny
	// test picture, since the variant with the highest bandwidth is taken.
	master := filepath.Join(dir, "master.m3u8")
	if data, err := os.ReadFile(master); err == nil {
		video, _, _ := strings.Cut(string(data), "\n\n")
		if err = os.WriteFile(master, []byte(video+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func fileDuration(t *testing.T, location string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", location).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", location, err)
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatal(err)
	}
	return seconds
}

// record downloads a stream that has an end. Nothing stops the task from outside.
func record(t *testing.T, playlist string, limits HLSLimits) TaskSnapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	global := NewGlobalDownloadTracker(time.Minute)
	task, err := NewStreamHLSTask(global, http.DefaultClient, playlist, filepath.Join(t.TempDir(), "out.ts"), false)
	if err != nil {
		t.Fatal(err)
	}
	task.Limits = limits
	if err = task.Download(ctx); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() != nil {
		t.Fatal("the task did not finish by itself")
	}
	if got := fileDuration(t, task.Snapshot().FileLocation); got < 5.5 || got > 6.6 {
		t.Errorf("the file plays for %.2f seconds, want about 6", got)
	}
	return task.Snapshot()
}

// requireStreams checks which kinds of stream the file holds.
func requireStreams(t *testing.T, location, want string) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", location).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", location, err)
	}
	seen := map[string]bool{}
	for _, kind := range strings.Fields(string(out)) {
		seen[strings.Trim(kind, ",")] = true
	}
	for _, kind := range strings.Fields(want) {
		if !seen[kind] {
			t.Errorf("the file has no %s, only %v", kind, seen)
		}
	}
}

func requireWhole(t *testing.T, got TaskSnapshot) {
	t.Helper()
	requireStreams(t, got.FileLocation, "video audio")
	if got.Duration != got.TotalDuration || got.Duration < 5900*time.Millisecond || got.Duration > 6100*time.Millisecond {
		t.Errorf("captured %v of %v, want 6s of 6s", got.Duration, got.TotalDuration)
	}
}

func TestHLSWithAnEnd(t *testing.T) {
	cases := map[string]struct {
		args     []string
		playlist string
	}{
		"mpeg-ts":                    {[]string{"out.m3u8"}, "out.m3u8"},
		"fmp4":                       {[]string{"-hls_segment_type", "fmp4", "out.m3u8"}, "out.m3u8"},
		"fmp4 and separate audio":    {[]string{"-map", "0:v", "-map", "1:a", "-hls_segment_type", "fmp4", "-var_stream_map", "v:0,agroup:a a:0,agroup:a", "-master_pl_name", "master.m3u8", "out_%v.m3u8"}, "master.m3u8"},
		"mpeg-ts and separate audio": {[]string{"-map", "0:v", "-map", "1:a", "-var_stream_map", "v:0,agroup:a a:0,agroup:a", "-master_pl_name", "master.m3u8", "out_%v.m3u8"}, "master.m3u8"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.FileServer(http.Dir(makeHLS(t, c.args...))))
			defer server.Close()
			for _, limits := range []HLSLimits{{}, {Segments: 4}, {Segments: 50}} {
				requireWhole(t, record(t, server.URL+"/"+c.playlist, limits))
			}
		})
	}
}

// A live playlist grows, and gets its end tag when the broadcast is over. The segments
// are slower than the reload, which must not make the task download them twice.
func TestHLSLiveThatEnds(t *testing.T) {
	dir := makeHLS(t, "out.m3u8")
	data, err := os.ReadFile(filepath.Join(dir, "out.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	header, rest, _ := strings.Cut(string(data), "#EXTINF")
	header = strings.ReplaceAll(header, "#EXT-X-PLAYLIST-TYPE:VOD\n", "")
	segments := strings.Split("#EXTINF"+strings.TrimSuffix(rest, "#EXT-X-ENDLIST\n"), "#EXTINF")[1:]

	var polls, requests atomic.Int64
	files := http.FileServer(http.Dir(dir))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, ".m3u8") {
			requests.Add(1)
			time.Sleep(1200 * time.Millisecond)
			files.ServeHTTP(w, r)
			return
		}
		listed := min(int(polls.Add(1))*2, len(segments))
		_, _ = fmt.Fprint(w, header)
		for _, segment := range segments[:listed] {
			_, _ = fmt.Fprint(w, "#EXTINF"+segment)
		}
		if listed == len(segments) {
			_, _ = fmt.Fprint(w, "#EXT-X-ENDLIST\n")
		}
	}))
	defer server.Close()

	requireWhole(t, record(t, server.URL+"/out.m3u8", HLSLimits{Segments: 3}))
	if got := int(requests.Load()); got != len(segments) {
		t.Errorf("%d segment requests for %d segments", got, len(segments))
	}
}

// A quality in a folder of its own lists its segments relative to that folder.
func TestHLSInSubfolders(t *testing.T) {
	for name, kind := range map[string]string{"mpeg-ts": "mpegts", "fmp4": "fmp4"} {
		t.Run(name, func(t *testing.T) {
			dir := makeHLS(t, "-hls_segment_type", kind, "out.m3u8")
			if err := os.MkdirAll(filepath.Join(dir, "site", "hd"), 0o750); err != nil {
				t.Fatal(err)
			}
			files, _ := filepath.Glob(filepath.Join(dir, "*.*"))
			for _, file := range files {
				if err := os.Rename(file, filepath.Join(dir, "site", "hd", filepath.Base(file))); err != nil {
					t.Fatal(err)
				}
			}
			master := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000\nhd/out.m3u8\n"
			if err := os.WriteFile(filepath.Join(dir, "site", "master.m3u8"), []byte(master), 0o600); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.FileServer(http.Dir(dir)))
			defer server.Close()
			requireWhole(t, record(t, server.URL+"/site/master.m3u8", HLSLimits{}))
		})
	}
}

func TestHLSLimits(t *testing.T) {
	dir := makeHLS(t, "-map", "0:v", "-map", "1:a", "-var_stream_map", "v:0,agroup:a a:0,agroup:a", "-master_pl_name", "master.m3u8", "out_%v.m3u8")
	files := http.FileServer(http.Dir(dir))

	t.Run("parallel requests, video and audio together", func(t *testing.T) {
		for _, limit := range []int{1, 3} {
			var busy, most atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, ".ts") {
					now := busy.Add(1)
					defer busy.Add(-1)
					for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
					}
					time.Sleep(40 * time.Millisecond)
				}
				files.ServeHTTP(w, r)
			}))
			requireWhole(t, record(t, server.URL+"/master.m3u8", HLSLimits{Segments: limit}))
			server.Close()
			if got := int(most.Load()); got != limit {
				t.Errorf("%d requests at once, want %d", got, limit)
			}
		}
	})

	t.Run("attempts", func(t *testing.T) {
		var failures atomic.Int64
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "out_02.ts") && failures.Add(-1) >= 0 {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			files.ServeHTTP(w, r)
		}))
		defer server.Close()
		failures.Store(3)
		limits := HLSLimits{Segments: 4, Attempts: 4, RetryPause: time.Millisecond}
		requireWhole(t, record(t, server.URL+"/master.m3u8", limits))

		failures.Store(3)
		limits.Attempts = 3
		task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/master.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
		if err != nil {
			t.Fatal(err)
		}
		task.Limits = limits
		if err = task.Download(context.Background()); err == nil || !strings.Contains(err.Error(), "after 3 attempts") || !strings.Contains(err.Error(), "503") {
			t.Errorf("got %v", err)
		}
	})
}

func TestHLSEncrypted(t *testing.T) {
	keys := t.TempDir()
	if err := os.WriteFile(filepath.Join(keys, "k.key"), []byte("0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	info := "secret.key\n" + filepath.ToSlash(filepath.Join(keys, "k.key")) + "\n"
	if err := os.WriteFile(filepath.Join(keys, "info"), []byte(info), 0o600); err != nil {
		t.Fatal(err)
	}
	files := http.FileServer(http.Dir(makeHLS(t, "-hls_key_info_file", filepath.ToSlash(filepath.Join(keys, "info")), "out.m3u8")))
	var asked atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/secret.key" {
			asked.Add(1)
			_, _ = w.Write([]byte("0123456789abcdef"))
			return
		}
		files.ServeHTTP(w, r)
	}))
	defer server.Close()
	requireWhole(t, record(t, server.URL+"/out.m3u8", HLSLimits{Segments: 6}))
	if asked.Load() != 1 {
		t.Errorf("the key was requested %d times", asked.Load())
	}
}

func TestHLSMissing(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/a.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err = task.Download(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Errorf("got %v", err)
	}
}

// Whatever fails or is canceled, Download has to return.
func TestHLSAlwaysReturns(t *testing.T) {
	dir := makeHLS(t, "-map", "0:v", "-map", "1:a", "-var_stream_map", "v:0,agroup:a a:0,agroup:a", "-master_pl_name", "master.m3u8", "out_%v.m3u8")
	files := http.FileServer(http.Dir(dir))
	for _, broken := range []string{"out_0", "out_1", "cancel"} { // the video, the audio, the user
		for segment := range 6 {
			ctx, cancel := context.WithCancel(context.Background())
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, fmt.Sprintf("%d.ts", segment)) {
					if broken == "cancel" {
						cancel()
					} else if strings.Contains(r.URL.Path, broken) {
						http.NotFound(w, r)
						return
					}
				}
				files.ServeHTTP(w, r)
			}))
			task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/master.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
			if err != nil {
				t.Fatal(err)
			}
			task.Limits = HLSLimits{Segments: 3, Attempts: 1}
			returned := make(chan error, 1)
			go func() { returned <- task.Download(ctx) }()
			select {
			case err = <-returned:
				if broken != "cancel" && err == nil {
					t.Errorf("%s, segment %d is missing, and that was no error", broken, segment)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("%s at segment %d: Download did not return", broken, segment)
			}
			cancel()
			server.Close()
		}
	}
}

// A full disk must be an error, not the end of the program.
func TestHLSWriteFails(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "out.ts"))
	if err != nil {
		t.Fatal(err)
	}
	muxer := NewStreamMuxer(file)
	_ = file.Close() // every write fails from here on
	data, err := os.ReadFile(filepath.Join(makeHLS(t, "out.m3u8"), "out0.ts"))
	if err != nil {
		t.Fatal(err)
	}
	output := &tsOutput{muxer: muxer, video: [][]byte{data}}
	if err = output.write(true, false); err == nil {
		t.Error("a failed write should be an error")
	}
}

// Segments that are not media must be an error at most. The parsers have never seen these.
func TestHLSGarbage(t *testing.T) {
	for _, kind := range []string{"mpegts", "fmp4"} {
		dir := makeHLS(t, "-hls_segment_type", kind, "out.m3u8")
		files := http.FileServer(http.Dir(dir))
		for seed := range int64(60) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := os.ReadFile(filepath.Join(dir, filepath.Base(r.URL.Path)))
				if err != nil || strings.HasSuffix(r.URL.Path, ".m3u8") {
					files.ServeHTTP(w, r)
					return
				}
				random := rand.New(rand.NewSource(seed))
				switch seed % 4 {
				case 0: // cut off
					data = data[:random.Intn(len(data))]
				case 1: // noise
					random.Read(data)
				case 2: // a few wrong bytes
					for range 20 {
						data[random.Intn(len(data))] = byte(random.Intn(256))
					}
				case 3: // a web page
					data = []byte("<html>please log in</html>")
				}
				_, _ = w.Write(data)
			}))
			task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/out.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
			if err != nil {
				t.Fatal(err)
			}
			task.Limits = HLSLimits{Segments: 3, Attempts: 1}
			returned := make(chan error, 1)
			go func() { returned <- task.Download(context.Background()) }()
			select {
			case err := <-returned:
				_ = err // damaged segments may be an error, or not
			case <-time.After(15 * time.Second):
				t.Fatalf("%s, seed %d: Download did not return", kind, seed)
			}
			server.Close()
		}
	}
}

func TestHLSKeepsGoing(t *testing.T) {
	files := http.FileServer(http.Dir(makeHLS(t, "out.m3u8")))

	t.Run("a segment that is gone is skipped when asked", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "out2.ts") {
				http.NotFound(w, r)
				return
			}
			files.ServeHTTP(w, r)
		}))
		defer server.Close()
		task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/out.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
		if err != nil {
			t.Fatal(err)
		}
		task.Limits = HLSLimits{Segments: 2, Attempts: 2, RetryPause: time.Millisecond, SkipFailed: true}
		if err = task.Download(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := task.Snapshot(); got.Missed != 1 || got.Segments != 5 {
			t.Errorf("got %+v", got)
		}
	})

	t.Run("a damaged segment only costs itself when asked", func(t *testing.T) {
		for _, kind := range []string{"mpegts", "fmp4"} {
			files := http.FileServer(http.Dir(makeHLS(t, "-hls_segment_type", kind, "out.m3u8")))
			for _, broken := range []string{"out0.", "out3."} {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.Contains(r.URL.Path, broken) {
						_, _ = fmt.Fprint(w, strings.Repeat("<html>please log in</html>", 50))
						return
					}
					files.ServeHTTP(w, r)
				}))
				task, err := NewStreamHLSTask(NewGlobalDownloadTracker(time.Minute), http.DefaultClient, server.URL+"/out.m3u8", filepath.Join(t.TempDir(), "out.ts"), false)
				if err != nil {
					t.Fatal(err)
				}
				task.Limits = HLSLimits{Segments: 2, SkipFailed: true}
				if err = task.Download(context.Background()); err != nil {
					t.Fatalf("%s, %s: %v", kind, broken, err)
				}
				server.Close()
				if got := fileDuration(t, task.Snapshot().FileLocation); got < 4.5 || got > 6.6 || task.Snapshot().Missed != 1 {
					t.Errorf("%s, %s: %.1f seconds, %d missed", kind, broken, got, task.Snapshot().Missed)
				}
			}
		}
	})

	t.Run("a request that hangs is tried again", func(t *testing.T) {
		var hung atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "out3.ts") && hung.CompareAndSwap(false, true) {
				<-r.Context().Done()
				return
			}
			files.ServeHTTP(w, r)
		}))
		defer server.Close()
		requireWhole(t, record(t, server.URL+"/out.m3u8", HLSLimits{Segments: 2, RetryPause: time.Millisecond, Stall: 200 * time.Millisecond}))
	})

	t.Run("the first playlist may fail once", func(t *testing.T) {
		var failed atomic.Bool
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if failed.CompareAndSwap(false, true) {
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			}
			files.ServeHTTP(w, r)
		}))
		defer server.Close()
		requireWhole(t, record(t, server.URL+"/out.m3u8", HLSLimits{RetryPause: time.Millisecond}))
	})
}
