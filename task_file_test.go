package gokhttp_download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// quick are limits that make tests fast.
func quick(threads int) FileLimits {
	return FileLimits{Threads: threads, Attempts: 4, RetryPause: time.Millisecond, Stall: 2 * time.Second}
}

func getFile(ctx context.Context, url, location string, limits FileLimits) error {
	global := NewGlobalDownloadTracker(time.Minute)
	defer global.Stop()
	return NewFileDownloadTask(global, &http.Client{Transport: &http.Transport{}}, location, url, limits).Download(ctx)
}

func handle(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL
}

// serveVersion serves body with ranges and an ETag.
func serveVersion(w http.ResponseWriter, r *http.Request, etag string, body []byte) {
	if etag != "" {
		w.Header().Set("ETag", `"`+etag+`"`)
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
}

func TestFileTask(t *testing.T) {
	body := testBody(9<<20 + 17)
	for _, size := range []int{0, 1, 1000, minChunk, len(body)} {
		for _, threads := range []int{1, 5} {
			for name, handler := range map[string]http.HandlerFunc{
				"ranges": func(w http.ResponseWriter, r *http.Request) { serveVersion(w, r, "a", body[:size]) },
				"plain": func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", fmt.Sprint(size))
					_, _ = w.Write(body[:size])
				},
				"no size": func(w http.ResponseWriter, _ *http.Request) { w.(http.Flusher).Flush(); _, _ = w.Write(body[:size]) },
			} {
				t.Run(fmt.Sprintf("%s, %d bytes, %d threads", name, size, threads), func(t *testing.T) {
					location := filepath.Join(t.TempDir(), "new folder", "file")
					if err := getFile(context.Background(), handle(t, handler), location, quick(threads)); err != nil {
						t.Fatal(err)
					}
					requireFile(t, location, body[:size])
				})
			}
		}
	}
}

// chaos is a server that breaks in every way a real one does, but never lies.
func chaos(t *testing.T, seed int64, body []byte) string {
	var count atomic.Int64
	return handle(t, func(w http.ResponseWriter, r *http.Request) {
		random := rand.New(rand.NewSource(seed*1000 + count.Add(1)))
		switch random.Intn(6) {
		case 0:
			w.WriteHeader([]int{500, 502, 503, 429, 408}[random.Intn(5)])
			return
		case 1:
			panic(http.ErrAbortHandler) // the connection drops before the answer
		case 2, 3:
			w = &dropping{ResponseWriter: w, left: random.Intn(2 << 20)} // or in the middle of it
		}
		serveVersion(w, r, "a", body)
	})
}

type dropping struct {
	http.ResponseWriter
	left int
}

func (d *dropping) Write(p []byte) (int, error) {
	if len(p) > d.left {
		_, _ = d.ResponseWriter.Write(p[:d.left])
		d.ResponseWriter.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	d.left -= len(p)
	return d.ResponseWriter.Write(p)
}

func TestFileTaskChaos(t *testing.T) {
	body := testBody(12 << 20)
	for seed := range int64(12) {
		location := filepath.Join(t.TempDir(), "file")
		url := chaos(t, seed, body)
		limits := quick(int(seed%6) + 1)
		limits.Attempts = 12
		// It is also interrupted at random moments, and continued with other limits.
		random := rand.New(rand.NewSource(seed))
		for round := 0; ; round++ {
			ctx, cancel := context.WithCancel(context.Background())
			if round < 5 {
				time.AfterFunc(time.Duration(random.Intn(25))*time.Millisecond, cancel)
			}
			limits.Threads = random.Intn(8) + 1
			err := getFile(ctx, url, location, limits)
			cancel()
			if err == nil {
				break
			}
			if round >= 5 {
				t.Fatalf("seed %d: %v", seed, err)
			}
		}
		requireFile(t, location, body)
	}
}

func TestFileTaskResume(t *testing.T) {
	old, changed := testBody(6<<20), bytes.Repeat([]byte("new "), 6<<18)
	if len(old) != len(changed) {
		t.Fatal("the two versions must have the same size, or it would be too easy")
	}
	// interrupted leaves a download behind that stopped after about a third.
	interrupted := func(t *testing.T, threads int) string {
		location := filepath.Join(t.TempDir(), "file")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var sent atomic.Int64
		url := handle(t, func(w http.ResponseWriter, r *http.Request) {
			serveVersion(&counting{ResponseWriter: w, sent: &sent, limit: 2 << 20, reached: cancel}, r, "old", old)
		})
		if err := getFile(ctx, url, location, quick(threads)); err == nil {
			t.Fatal("this download should have been interrupted")
		}
		return location
	}

	t.Run("continues, with any number of threads", func(t *testing.T) {
		for _, threads := range [][2]int{{1, 1}, {1, 4}, {4, 1}, {3, 7}} {
			location := interrupted(t, threads[0])
			var sent atomic.Int64
			url := handle(t, func(w http.ResponseWriter, r *http.Request) {
				serveVersion(&counting{ResponseWriter: w, sent: &sent, limit: 1 << 40}, r, "old", old)
			})
			if err := getFile(context.Background(), url, location, quick(threads[1])); err != nil {
				t.Fatal(err)
			}
			requireFile(t, location, old)
			if sent.Load() > 5<<20 {
				t.Errorf("%v threads: %d bytes were sent again", threads, sent.Load())
			}
		}
	})

	t.Run("starts over when the file has changed", func(t *testing.T) {
		for _, threads := range []int{1, 4} {
			location := interrupted(t, threads)
			url := handle(t, func(w http.ResponseWriter, r *http.Request) { serveVersion(w, r, "new", changed) })
			if err := getFile(context.Background(), url, location, quick(threads)); err != nil {
				t.Fatal(err)
			}
			requireFile(t, location, changed)
		}
	})

	t.Run("a finished file is only confirmed", func(t *testing.T) {
		location := filepath.Join(t.TempDir(), "file")
		var sent atomic.Int64
		version, content := "old", old
		url := handle(t, func(w http.ResponseWriter, r *http.Request) {
			serveVersion(&counting{ResponseWriter: w, sent: &sent, limit: 1 << 40}, r, version, content)
		})
		for round := range 2 {
			sent.Store(0)
			if err := getFile(context.Background(), url, location, quick(3)); err != nil {
				t.Fatal(err)
			}
			if round == 1 && sent.Load() > 10 {
				t.Errorf("%d bytes were sent again", sent.Load())
			}
		}
		requireFile(t, location, old)
		version, content = "new", changed
		if err := getFile(context.Background(), url, location, quick(3)); err != nil {
			t.Fatal(err)
		}
		requireFile(t, location, changed)
	})

	t.Run("a damaged state is not trusted", func(t *testing.T) {
		url := handle(t, func(w http.ResponseWriter, r *http.Request) { serveVersion(w, r, "old", old) })
		for _, state := range []string{"", "{", "null", "{}", `{"size":-5,"chunks":[{}]}`, `{"size":6291456,"ranges":true,"chunks":[null]}`,
			`{"size":6291456,"ranges":true,"chunks":[{"start":0,"end":6291456,"done":99999999}]}`,
			`{"size":6291456,"ranges":true,"chunks":[{"start":0,"end":100,"done":100}]}`} {
			location := filepath.Join(t.TempDir(), "file")
			if err := errors.Join(os.WriteFile(location, changed, 0o600), os.WriteFile(location+StateSuffix, []byte(state), 0o600)); err != nil {
				t.Fatal(err)
			}
			if err := getFile(context.Background(), url, location, quick(2)); err != nil {
				t.Fatalf("%s: %v", state, err)
			}
			requireFile(t, location, old)
		}
	})
}

// counting counts what is sent, and calls reached once it is limit.
type counting struct {
	http.ResponseWriter
	sent    *atomic.Int64
	limit   int64
	reached func()
}

func (c *counting) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	if c.sent.Add(int64(n)) >= c.limit {
		c.ResponseWriter.(http.Flusher).Flush()
		time.Sleep(50 * time.Millisecond)
		c.reached()
		panic(http.ErrAbortHandler)
	}
	return n, err
}

func TestFileTaskErrors(t *testing.T) {
	location := func() string { return filepath.Join(t.TempDir(), "file") }
	var requests atomic.Int64

	t.Run("a refusal isn't repeated", func(t *testing.T) {
		requests.Store(0)
		url := handle(t, func(w http.ResponseWriter, _ *http.Request) {
			requests.Add(1)
			http.Error(w, "no", http.StatusForbidden)
		})
		err := getFile(context.Background(), url, location(), quick(3))
		if err == nil || !strings.Contains(err.Error(), "403") || requests.Load() != 1 {
			t.Errorf("got %v after %d requests", err, requests.Load())
		}
	})

	t.Run("a server that says nothing is given up on", func(t *testing.T) {
		url := handle(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
		limits := FileLimits{Attempts: 2, RetryPause: time.Millisecond, Stall: 50 * time.Millisecond}
		began := time.Now()
		err := getFile(context.Background(), url, location(), limits)
		if err == nil || !strings.Contains(err.Error(), "no data for 50ms") || time.Since(began) > 5*time.Second {
			t.Errorf("got %v after %s", err, time.Since(began))
		}
	})

	t.Run("a connection that stalls is replaced", func(t *testing.T) {
		body := testBody(3 << 20)
		requests.Store(0)
		url := handle(t, func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(body)-1, len(body)))
				w.Header().Set("ETag", `"a"`)
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(body[:5000])
				w.(http.Flusher).Flush()
				<-r.Context().Done()
				return
			}
			serveVersion(w, r, "a", body)
		})
		limits := quick(1)
		limits.Stall = 200 * time.Millisecond
		path := location()
		if err := getFile(context.Background(), url, path, limits); err != nil {
			t.Fatal(err)
		}
		requireFile(t, path, body)
	})

	t.Run("a slow reader is not a stall", func(t *testing.T) {
		url := handle(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(testBody(300_000)) })
		resp, err := getWatched(context.Background(), http.DefaultClient, url, 100*time.Millisecond, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		time.Sleep(300 * time.Millisecond)
		if data, err := io.ReadAll(resp.Body); err != nil || len(data) != 300_000 {
			t.Errorf("got %d bytes, %v", len(data), err)
		}
	})

	t.Run("a file that can't be written", func(t *testing.T) {
		url := handle(t, func(w http.ResponseWriter, r *http.Request) { serveVersion(w, r, "a", testBody(1000)) })
		folder := t.TempDir()
		if err := os.WriteFile(filepath.Join(folder, "something"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := getFile(context.Background(), url, folder, quick(1)); err == nil {
			t.Error("writing to a folder should fail")
		}
	})
}
