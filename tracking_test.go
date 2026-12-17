package gokhttp_download

import (
	"bytes"
	"context"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests run against a local server, unlike the ones in live_test.go.

func testBody(size int) []byte {
	body := make([]byte, size)
	rand.New(rand.NewSource(1)).Read(body)
	return body
}

// rangeServer serves body with range support.
func rangeServer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "file.bin", time.Unix(0, 0), bytes.NewReader(body))
	}))
	t.Cleanup(server.Close)
	return server
}

func requireFile(t *testing.T, location string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(location)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the file has %d bytes and differs from the %d served", len(got), len(want))
	}
}

func TestTracker(t *testing.T) {
	t.Run("a snapshot has the task's numbers", func(t *testing.T) {
		body := testBody(5000)
		global := NewGlobalDownloadTracker(time.Second)
		defer global.Stop()
		task := NewFileDownloadTask(global, http.DefaultClient, filepath.Join(t.TempDir(), "file.bin"), rangeServer(t, body).URL, FileLimits{Threads: 2})
		if err := task.Download(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := task.Snapshot(); got.DownloadedBytes != 5000 || got.TotalBytes != 5000 || got.Type != DownloadTypeThreaded {
			t.Fatalf("unexpected snapshot: %+v", got)
		}
	})

	t.Run("Advance detects idling without rendering", func(t *testing.T) {
		global := NewGlobalDownloadTracker(20 * time.Millisecond)
		global.DownloadedBytes.Add(10)
		global.Advance()
		if global.IdleTimeoutExceeded() {
			t.Fatal("new bytes arrived, this is not idle")
		}
		global.Advance()
		time.Sleep(30 * time.Millisecond)
		if !global.IdleTimeoutExceeded() {
			t.Fatal("nothing arrived for longer than the timeout")
		}
	})

	t.Run("progress without a size or a speed has no nonsense numbers", func(t *testing.T) {
		for _, values := range [][3]uint64{{0, 0, 0}, {0, 50, 100}, {10, 120, 100}} {
			sb := new(strings.Builder)
			progress(sb, values[0], values[1], values[2], 40)
			if strings.Contains(sb.String(), "NaN") || strings.Contains(sb.String(), "Inf") || strings.Contains(sb.String(), "-") {
				t.Errorf("%v renders as %s", values, sb)
			}
		}
	})
}
