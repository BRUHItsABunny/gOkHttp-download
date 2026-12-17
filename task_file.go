package gokhttp_download

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/dustin/go-humanize"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	gokhttp_requests "github.com/BRUHItsABunny/gOkHttp/requests"
	"golang.org/x/sync/errgroup"
)

const (
	// minChunk is the smallest part of a file that is worth a request of its own.
	minChunk = 1 << 20
	// maxChunk bounds what one slow connection can hold up at the end.
	maxChunk = 64 << 20
	// copyBuffer is how much is written at a time.
	copyBuffer = 128 << 10
	// stateInterval is how often the state is saved. It is what a crash can cost.
	stateInterval = time.Second
	// StateSuffix is what the state file of a FileDownloadTask adds to the file's name. The
	// state stays next to a finished file, so that it isn't downloaded again. Delete it once
	// the file has been used or renamed.
	StateSuffix = ".state"
)

// FileLimits bounds what a file download asks of the server. A field that is 0 has its
// default.
type FileLimits struct {
	// Threads is how many parts are downloaded at once. Default 1.
	Threads int
	// Attempts is how often a part is tried without receiving anything before the download
	// fails. A connection that drops after some data doesn't count. Default 3.
	Attempts int
	// RetryPause is the pause before the second attempt. It doubles with every next one.
	// Default 500ms.
	RetryPause time.Duration
	// Stall is how long a request may go without data before it is tried again. Default 30s.
	Stall time.Duration
}

func (l FileLimits) withDefaults() FileLimits {
	if l.Threads < 1 {
		l.Threads = 1
	}
	if l.Attempts < 1 {
		l.Attempts = 3
	}
	if l.RetryPause <= 0 {
		l.RetryPause = 500 * time.Millisecond
	}
	if l.Stall <= 0 {
		l.Stall = 30 * time.Second
	}
	return l
}

// FileDownloadTask downloads one file, in several parts at once if the server allows it.
//
// Parts are written to their place in the file, and a state file remembers how far each one
// is. A later run continues from there with any number of threads, after checking with the
// server that the file is still the same one.
type FileDownloadTask struct {
	Global  *GlobalDownloadTracker    `json:"-"`
	HClient *http.Client              `json:"-"`
	ReqOpts []gokhttp_requests.Option `json:"-"`
	Limits  FileLimits                `json:"-"`

	FileLocation string `json:"fileLocation"`
	FileURL      string `json:"fileURL"`

	downloaded, total atomic.Int64
	delta             atomic.Int64
}

// NewFileDownloadTask prepares a download. Nothing happens before Download is called.
func NewFileDownloadTask(global *GlobalDownloadTracker, hClient *http.Client, fileLocation, fileURL string, limits FileLimits, opts ...gokhttp_requests.Option) *FileDownloadTask {
	return &FileDownloadTask{Global: global, HClient: hClient, ReqOpts: opts, Limits: limits.withDefaults(), FileLocation: fileLocation, FileURL: fileURL}
}

// Type implements DownloadTask.
func (ft *FileDownloadTask) Type() DownloadType { return DownloadTypeThreaded }

// Progress implements DownloadTask.
func (ft *FileDownloadTask) Progress(sb *strings.Builder) error {
	sb.WriteString(Truncate(ft.FileLocation, 128, 0) + "\n")
	progress(sb, unsigned(ft.delta.Load()), unsigned(ft.downloaded.Load()), unsigned(ft.total.Load()), 40)
	return nil
}

// ResetDelta implements DownloadTask.
func (ft *FileDownloadTask) ResetDelta() { ft.delta.Store(0) }

// Snapshot implements Snapshotter.
func (ft *FileDownloadTask) Snapshot() TaskSnapshot {
	return TaskSnapshot{
		Type:            DownloadTypeThreaded,
		FileLocation:    ft.FileLocation,
		DownloadedBytes: unsigned(ft.downloaded.Load()),
		TotalBytes:      unsigned(ft.total.Load()),
	}
}

// fileChunk is a part of the file: the bytes from Start up to, not including, End.
type fileChunk struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // -1 when the server doesn't say how long the file is
	Done  int64 `json:"done"`
	// done is Done while the download runs, when it is written by one goroutine and read by
	// the one that saves the state.
	done atomic.Int64
}

func (c *fileChunk) finished() bool { return c.End >= 0 && c.Start+c.done.Load() >= c.End }

// fileState is what is needed to continue a download.
type fileState struct {
	Size int64 `json:"size"` // -1 when unknown
	// Validator identifies this version of the file: its ETag, or else its modification date.
	Validator string       `json:"validator,omitempty"`
	Ranges    bool         `json:"ranges"`
	Chunks    []*fileChunk `json:"chunks"`
}

// errChanged means the server has another file than the one that was partly downloaded.
var errChanged = errors.New("the file on the server has changed")

// permanentError is one that trying again can't fix.
type permanentError struct{ error }

func (e permanentError) Unwrap() error { return e.error }

// statusError is an HTTP status that isn't a file.
type statusError struct {
	status int
	after  time.Duration // what the server asks to wait
}

func (e statusError) Error() string { return fmt.Sprintf("unexpected HTTP status %d", e.status) }

func (e statusError) temporary() bool {
	return e.status >= 500 || e.status == http.StatusRequestTimeout || e.status == http.StatusTooManyRequests
}

// Download implements DownloadTask.
func (ft *FileDownloadTask) Download(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for !ft.Global.GraceFulStop.Load() {
			select {
			case <-ticker.C:
			case <-ctx.Done():
				return
			}
		}
		cancel()
	}()
	ft.Global.Add(1)
	defer ft.Global.Done()
	ft.Global.TotalFiles.Inc()
	ft.Global.Tasks.Set(ft.FileLocation, ft)

	err := ft.download(ctx, ft.load())
	if errors.Is(err, errChanged) {
		err = ft.download(ctx, nil) // from the start, once
	}
	if err != nil {
		return err
	}
	ft.Global.DownloadedFiles.Inc()
	ft.Global.Tasks.Del(ft.FileLocation)
	return nil
}

func (ft *FileDownloadTask) download(ctx context.Context, state *fileState) error {
	var first *http.Response
	var err error
	if state == nil {
		if state, first, err = ft.begin(ctx); err != nil {
			return err
		}
	} else if state.finished() {
		return ft.confirm(ctx, state)
	}
	if first != nil {
		defer func() { _ = first.Body.Close() }()
	}

	file, err := os.OpenFile(ft.FileLocation, os.O_CREATE|os.O_WRONLY, 0o666) //nolint:gosec // a download is for everyone the umask allows
	if err != nil {
		return fmt.Errorf("os.OpenFile: %w", err)
	}
	err = ft.run(ctx, file, state, first)
	if closeErr := file.Close(); err == nil && closeErr != nil {
		err = fmt.Errorf("file.Close: %w", closeErr)
	}
	if err == nil && state.Size < 0 {
		state.Size = state.Chunks[0].done.Load()
		state.Chunks[0].End = state.Size
		ft.total.Store(state.Size)
	}
	if saveErr := ft.save(state); err == nil && saveErr != nil {
		err = saveErr
	}
	return err
}

// begin asks for the file and works out its parts from the answer. The answer is returned
// too: it is the start of the first part.
func (ft *FileDownloadTask) begin(ctx context.Context) (*fileState, *http.Response, error) {
	if err := os.MkdirAll(filepath.Dir(ft.FileLocation), os.ModePerm); err != nil { //nolint:gosec // the umask of the user decides
		return nil, nil, fmt.Errorf("os.MkdirAll: %w", err)
	}
	var resp *http.Response
	err := ft.retry(ctx, func() (bool, error) {
		var err error
		resp, err = ft.request(ctx, "bytes=0-", "")
		var status statusError
		if errors.As(err, &status) && status.status == http.StatusRequestedRangeNotSatisfiable {
			resp, err = ft.request(ctx, "", "") // an empty file has no first byte
		}
		return false, err
	})
	if err != nil {
		return nil, nil, err
	}
	state := &fileState{Size: resp.ContentLength, Validator: validator(resp.Header)}
	if start, size, ok := contentRange(resp.Header); resp.StatusCode == http.StatusPartialContent {
		if !ok || start != 0 {
			_ = resp.Body.Close()
			return nil, nil, fmt.Errorf("the server sent a part that was not asked for: %q", resp.Header.Get("Content-Range"))
		}
		state.Size, state.Ranges = size, size > 0
	}
	state.split(ft.Limits.Threads)

	// What an earlier run left is of no use without its state.
	if err = os.Remove(ft.FileLocation); err != nil && !errors.Is(err, os.ErrNotExist) {
		_ = resp.Body.Close()
		return nil, nil, fmt.Errorf("os.Remove: %w", err)
	}
	return state, resp, nil
}

// split divides what isn't downloaded yet. There are more parts than threads, so that the
// fast connections take work from the slow ones.
func (s *fileState) split(threads int) {
	if len(s.Chunks) == 0 {
		s.Chunks = []*fileChunk{{Start: 0, End: s.Size}}
	}
	if !s.Ranges || threads < 2 {
		return
	}
	var left int64
	for _, chunk := range s.Chunks {
		left += chunk.End - chunk.Start - chunk.done.Load()
	}
	size := min(max(left/int64(threads*4), minChunk), maxChunk)
	var chunks []*fileChunk
	for _, chunk := range s.Chunks {
		for chunk.End-chunk.Start-chunk.done.Load() > size+size/2 {
			at := chunk.Start + chunk.done.Load() + size
			rest := &fileChunk{Start: at, End: chunk.End}
			chunk.End = at
			chunks = append(chunks, chunk)
			chunk = rest
		}
		chunks = append(chunks, chunk)
	}
	s.Chunks = chunks
}

func (s *fileState) finished() bool {
	for _, chunk := range s.Chunks {
		if !chunk.finished() {
			return false
		}
	}
	return true
}

// confirm asks whether a file that is already complete is still the one on the server.
func (ft *FileDownloadTask) confirm(ctx context.Context, state *fileState) error {
	ft.count(state)
	if state.Size == 0 || !state.Ranges {
		return errChanged // it can't be asked, and is either small or has to start over anyway
	}
	return ft.retry(ctx, func() (bool, error) {
		resp, err := ft.request(ctx, "bytes=0-0", state.Validator)
		if err != nil {
			return false, err
		}
		_ = resp.Body.Close()
		return false, state.check(resp, 0)
	})
}

// check makes sure that a response is the part of the file that was asked for.
func (s *fileState) check(resp *http.Response, start int64) error {
	at, size, ok := contentRange(resp.Header)
	if resp.StatusCode != http.StatusPartialContent || !ok || size != s.Size {
		return permanentError{errChanged}
	}
	if at != start {
		return permanentError{fmt.Errorf("the server sent the part from %d, not %d", at, start)}
	}
	return nil
}

// count starts the counters with what an earlier run downloaded.
func (ft *FileDownloadTask) count(state *fileState) {
	var done int64
	for _, chunk := range state.Chunks {
		done += chunk.done.Load()
	}
	ft.downloaded.Store(done)
	ft.total.Store(state.Size)
	ft.Global.DownloadedBytes.Add(uint64(done))
	ft.Global.TotalBytes.Add(uint64(max(state.Size, 0)))
}

// run downloads the parts that are missing.
func (ft *FileDownloadTask) run(ctx context.Context, file *os.File, state *fileState, first *http.Response) error {
	if state.Size > 0 {
		// Find out now if it doesn't fit, where the system can tell.
		if err := file.Truncate(state.Size); err != nil {
			return fmt.Errorf("file.Truncate: %w", err)
		}
	}
	ft.count(state)

	saved := make(chan struct{})
	stopSaving := make(chan struct{})
	go func() {
		defer close(saved)
		ticker := time.NewTicker(stateInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				_ = ft.save(state) // the last one, after the download, is the one that counts
			case <-stopSaving:
				return
			}
		}
	}()
	defer func() {
		close(stopSaving)
		<-saved
	}()

	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(ft.Limits.Threads)
	for _, chunk := range state.Chunks {
		if chunk.finished() {
			continue
		}
		response := first // only the first part can use it
		first = nil
		group.Go(func() error {
			ft.Global.TotalThreads.Inc()
			defer ft.Global.TotalThreads.Dec()
			return ft.fetch(ctx, file, state, chunk, response)
		})
	}
	return group.Wait()
}

// fetch downloads one part, and continues it when the connection drops.
func (ft *FileDownloadTask) fetch(ctx context.Context, file *os.File, state *fileState, chunk *fileChunk, resp *http.Response) error {
	return ft.retry(ctx, func() (bool, error) {
		if resp == nil {
			var err error
			if resp, err = ft.requestChunk(ctx, state, chunk); err != nil {
				return false, err
			}
		}
		before := chunk.done.Load()
		err := ft.copy(ctx, file, chunk, resp.Body)
		_ = resp.Body.Close()
		resp = nil
		return chunk.done.Load() > before, err
	})
}

func (ft *FileDownloadTask) requestChunk(ctx context.Context, state *fileState, chunk *fileChunk) (*http.Response, error) {
	if !state.Ranges {
		// The only way is from the start.
		ft.add(chunk, -chunk.done.Load())
		return ft.request(ctx, "", "")
	}
	start := chunk.Start + chunk.done.Load()
	resp, err := ft.request(ctx, fmt.Sprintf("bytes=%d-%d", start, chunk.End-1), state.Validator)
	if err != nil {
		return nil, err
	}
	if err = state.check(resp, start); err != nil {
		_ = resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// copy writes a response to its place in the file.
func (ft *FileDownloadTask) copy(ctx context.Context, file *os.File, chunk *fileChunk, body io.Reader) error {
	buffer := make([]byte, copyBuffer)
	for {
		done := chunk.done.Load()
		room := int64(len(buffer))
		if chunk.End >= 0 {
			room = min(room, chunk.End-chunk.Start-done)
			if room <= 0 {
				return nil
			}
		}
		n, err := body.Read(buffer[:room])
		if n > 0 {
			if _, writeErr := file.WriteAt(buffer[:n], chunk.Start+done); writeErr != nil {
				return permanentError{fmt.Errorf("file.WriteAt: %w", writeErr)}
			}
			ft.add(chunk, int64(n))
		}
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, io.EOF):
			if chunk.End < 0 || chunk.finished() {
				return nil
			}
			return io.ErrUnexpectedEOF
		case err != nil:
			return fmt.Errorf("body.Read: %w", err)
		}
	}
}

func (ft *FileDownloadTask) add(chunk *fileChunk, n int64) {
	chunk.done.Add(n)
	ft.downloaded.Add(n)
	ft.Global.DownloadedBytes.Add(uint64(n)) //nolint:gosec // a negative number wraps around to a subtraction
	if n > 0 {
		ft.delta.Add(n)
		ft.Global.DeltaBytes.Add(uint64(n))
	}
}

// retry calls attempt until it works. attempt says whether it made progress, which starts
// the count over.
func (ft *FileDownloadTask) retry(ctx context.Context, attempt func() (progress bool, err error)) error {
	pause := ft.Limits.RetryPause
	for failures := 0; ; {
		progress, err := attempt()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var permanent permanentError
		if errors.As(err, &permanent) {
			return permanent.error
		}
		var status statusError
		if errors.As(err, &status) && !status.temporary() {
			return err
		}
		if progress {
			failures, pause = 0, ft.Limits.RetryPause
		}
		if failures++; failures >= ft.Limits.Attempts {
			return fmt.Errorf("after %d attempts: %w", failures, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(max(pause, status.after)):
		}
		pause *= 2
	}
}

// request sends a GET and returns its response if that has a file in it.
func (ft *FileDownloadTask) request(ctx context.Context, ranges, ifRange string) (*http.Response, error) {
	resp, err := getWatched(ctx, ft.HClient, ft.FileURL, ft.Limits.Stall, func(req *http.Request) {
		// A compressed answer would have other positions than the file.
		req.Header.Set("Accept-Encoding", "identity")
		if ranges != "" {
			req.Header.Set("Range", ranges)
			if ifRange != "" {
				req.Header.Set("If-Range", ifRange)
			}
		}
	}, ft.ReqOpts...)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		_ = resp.Body.Close()
		seconds, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return nil, statusError{status: resp.StatusCode, after: time.Duration(min(max(seconds, 0), 60)) * time.Second}
	}
	return resp, nil
}

// validator returns what identifies this version of a file in If-Range. A weak ETag can't.
func validator(header http.Header) string {
	if etag := header.Get("ETag"); etag != "" && !strings.HasPrefix(etag, "W/") {
		return etag
	}
	return header.Get("Last-Modified")
}

// contentRange reads "bytes 0-99/1000". ok is false without a size.
func contentRange(header http.Header) (start, size int64, ok bool) {
	span, total, _ := strings.Cut(strings.TrimPrefix(header.Get("Content-Range"), "bytes "), "/")
	first, _, _ := strings.Cut(span, "-")
	start, startErr := strconv.ParseInt(strings.TrimSpace(first), 10, 64)
	size, sizeErr := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	return start, size, startErr == nil && sizeErr == nil
}

// load reads the state of an earlier run. It returns nil when there is none that can be
// trusted.
func (ft *FileDownloadTask) load() *fileState {
	data, err := os.ReadFile(ft.FileLocation + StateSuffix)
	if err != nil {
		return nil
	}
	state := new(fileState)
	if json.Unmarshal(data, state) != nil || len(state.Chunks) == 0 || state.Size < 0 {
		return nil
	}
	info, err := os.Stat(ft.FileLocation)
	if err != nil || info.Size() != state.Size {
		return nil
	}
	next := int64(0)
	for _, chunk := range state.Chunks {
		if chunk == nil || chunk.Start != next || chunk.End < chunk.Start || chunk.Done < 0 || chunk.Done > chunk.End-chunk.Start {
			return nil
		}
		next = chunk.End
		chunk.done.Store(chunk.Done)
	}
	if next != state.Size {
		return nil
	}
	if !state.Ranges && !state.finished() {
		return nil // it can't be continued
	}
	state.split(ft.Limits.Threads)
	return state
}

// save writes the state, through another file so that a crash can't leave half of it.
func (ft *FileDownloadTask) save(state *fileState) error {
	copied := fileState{Size: state.Size, Validator: state.Validator, Ranges: state.Ranges}
	for _, chunk := range state.Chunks {
		copied.Chunks = append(copied.Chunks, &fileChunk{Start: chunk.Start, End: chunk.End, Done: chunk.done.Load()})
	}
	data, err := json.Marshal(&copied)
	if err != nil {
		return fmt.Errorf("json.Marshal: %w", err)
	}
	path := ft.FileLocation + StateSuffix
	if err = os.WriteFile(path+".new", data, 0o600); err != nil {
		return fmt.Errorf("os.WriteFile: %w", err)
	}
	if err = os.Rename(path+".new", path); err != nil {
		return fmt.Errorf("os.Rename: %w", err)
	}
	return nil
}

// unsigned is for counts, where less than 0 means that it isn't known.
func unsigned(count int64) uint64 { return uint64(max(count, 0)) } //nolint:gosec // it is not negative

// progress writes a bar with the size, speed and time left of a download.
func progress(result *strings.Builder, delta, downloaded, totalSize uint64, barSize int) {
	result.WriteString("[")
	percentage := 0.0
	if totalSize > 0 {
		percentage = math.Min(float64(downloaded)/float64(totalSize), 1)
	}
	pieces := int(math.Floor(float64(barSize) * percentage))
	for i := 0; i < pieces; i++ {
		result.WriteString("X")
	}
	for i := 0; i < barSize-pieces; i++ {
		result.WriteString(" ")
	}
	result.WriteString("]")
	eta := "unknown"
	if totalSize > 0 && downloaded >= totalSize {
		eta = "0s"
	} else if totalSize > 0 && delta > 0 {
		eta = (time.Second * time.Duration(math.Ceil(float64(totalSize-downloaded)/float64(delta)))).String()
	}
	fmt.Fprintf(result, " (%.2f%% at %s/s, ETA: %s)\n", percentage*100, humanize.Bytes(delta), eta)
}
