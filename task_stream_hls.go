package gokhttp_download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	gokhttp_requests "github.com/BRUHItsABunny/gOkHttp/requests"
	gokhttp_responses "github.com/BRUHItsABunny/gOkHttp/responses"
	"github.com/cornelk/hashmap"
	"github.com/dustin/go-humanize"
	"github.com/etherlabsio/go-m3u8/m3u8"
	"go.uber.org/atomic"
	"golang.org/x/sync/errgroup"
)

// HLSVariant represents a video variant stream from the master playlist,
// sorted by bandwidth descending (index 0 = highest quality).
type HLSVariant struct {
	Bandwidth        int
	AverageBandwidth *int
	Resolution       *m3u8.Resolution
	Codecs           *string
	Name             *string
	FrameRate        *float64
	PlaylistItem     *m3u8.PlaylistItem
}

// HLSAudioRendition represents an audio rendition from the master playlist,
// associated with a specific video variant's audio group.
type HLSAudioRendition struct {
	GroupID   string
	Name      string
	Language  *string
	Channels  *string
	URI       *string
	MediaItem *m3u8.MediaItem
}

// HLSStreamSelector configures which video and audio stream indices to download.
// Index 0 is the highest quality (sorted by bandwidth descending).
type HLSStreamSelector struct {
	VideoIndex int // index into sorted video variants (default 0 = highest)
	AudioIndex int // index into sorted audio renditions (default 0 = first match)
}

// ErrNotMaster is returned for a playlist that lists segments, not qualities. Such a
// stream has nothing to choose.
var ErrNotMaster = errors.New("playlist is not a master playlist")

// SortHLSStreams fetches and parses the master playlist, returning video variants
// sorted by bandwidth descending and audio renditions for the selected video variant.
// This allows callers to inspect available qualities before starting a download.
func SortHLSStreams(ctx context.Context, hClient *http.Client, playlistUrl string, opts ...gokhttp_requests.Option) ([]HLSVariant, []HLSAudioRendition, error) {
	req, err := gokhttp_requests.MakeGETRequest(ctx, playlistUrl, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("requests.MakeGETRequest: %w", err)
	}
	resp, err := hClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("hClient.Do: %w", err)
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_ = resp.Body.Close()
		return nil, nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	respText, err := gokhttp_responses.ResponseText(resp)
	if err != nil {
		return nil, nil, fmt.Errorf("responses.ResponseText: %w", err)
	}
	playList, err := m3u8.ReadString(respText)
	if err != nil {
		return nil, nil, fmt.Errorf("m3u8.ReadString: %w", err)
	}
	if !playList.IsMaster() {
		return nil, nil, ErrNotMaster
	}

	return sortHLSPlaylist(playList)
}

// sortHLSPlaylist extracts and sorts video variants and audio renditions from a parsed master playlist.
func sortHLSPlaylist(playList *m3u8.Playlist) ([]HLSVariant, []HLSAudioRendition, error) {
	playlists := playList.Playlists()
	if len(playlists) == 0 {
		return nil, nil, errors.New("no variant streams found in master playlist")
	}

	// Sort video variants by bandwidth descending
	// Stable, so that an index means the same each time the playlist is read
	sort.SliceStable(playlists, func(i, j int) bool {
		return playlists[i].Bandwidth > playlists[j].Bandwidth
	})

	variants := make([]HLSVariant, len(playlists))
	for i, pl := range playlists {
		variants[i] = HLSVariant{
			Bandwidth:        pl.Bandwidth,
			AverageBandwidth: pl.AverageBandwidth,
			Resolution:       pl.Resolution,
			Codecs:           pl.Codecs,
			Name:             pl.Name,
			FrameRate:        pl.FrameRate,
			PlaylistItem:     pl,
		}
	}

	// Collect all audio renditions
	var audioRenditions []HLSAudioRendition
	for _, item := range playList.Items {
		if mediaItem, ok := item.(*m3u8.MediaItem); ok {
			if mediaItem.Type == "AUDIO" && mediaItem.URI != nil {
				audioRenditions = append(audioRenditions, HLSAudioRendition{
					GroupID:   mediaItem.GroupID,
					Name:      mediaItem.Name,
					Language:  mediaItem.Language,
					Channels:  mediaItem.Channels,
					URI:       mediaItem.URI,
					MediaItem: mediaItem,
				})
			}
		}
	}

	return variants, audioRenditions, nil
}

// SequencedSegment wraps a segment item with its media sequence number.
type SequencedSegment struct {
	MSN     int
	Segment *m3u8.SegmentItem
	Key     *EncryptionInfo // nil when the segment is not encrypted
	url     string
}

// SequencedBuffer wraps downloaded segment data with its media sequence number.
type SequencedBuffer struct {
	MSN  int
	Data []byte
}

type StreamFormat int

const (
	StreamFormatTS StreamFormat = iota
	StreamFormatFMP4
)

type StreamStats struct {
	DownloadedSegments *atomic.Uint64 `json:"downloadedSegments"`
	DownloadedDuration *atomic.Int64  `json:"downloadedDuration"`
	DownloadedBytes    *atomic.Uint64 `json:"downloadedBytes"`
	// TotalDuration is the playing time of the whole stream in milliseconds. It is 0 until
	// the playlist says where the stream ends: at once for VOD, at the end for live.
	TotalDuration *atomic.Int64 `json:"totalDuration"`
	// MissedSegments is how many segments HLSLimits.SkipFailed skipped.
	MissedSegments *atomic.Uint64 `json:"missedSegments"`
}

type StreamHLSTask struct {
	// Tracking ref
	Global  *GlobalDownloadTracker    `json:"-"`
	HClient *http.Client              `json:"-"`
	ReqOpts []gokhttp_requests.Option `json:"-"`

	// Muxers (only one is used, based on Format)
	Muxer       *StreamMuxer `json:"-"`
	FMP4Demuxer *FMP4Demuxer `json:"-"`
	TaskStats   *StreamStats `json:"taskStats"`

	TaskType       DownloadType                    `json:"taskType"`
	TaskVersion    DownloadVersion                 `json:"taskVersion"`
	FileName       *atomic.String                  `json:"fileName"`
	FileLocation   *atomic.String                  `json:"fileLocation"`
	PlayListUrl    *atomic.String                  `json:"playListUrl"`
	BaseUrl        *url.URL                        `json:"-"`
	Opts           []gokhttp_requests.Option       `json:"-"`
	SegmentChan    chan SequencedSegment           `json:"-"`
	BufferChan     chan SequencedBuffer            `json:"-"`
	SegmentCache   *hashmap.Map[string, time.Time] `json:"-"`
	keyCache       *hashmap.Map[string, []byte]    `json:"-"`
	SaveSegments   bool                            `json:"-"`
	segmentCounter *atomic.Uint64                  `json:"-"`

	// Format detection (set during getSegments init)
	Format     StreamFormat `json:"format"`
	outputFile *os.File
	initDone   chan struct{} // closed after getSegments finishes initialization

	// Limits bounds parallel requests and retries
	Limits HLSLimits `json:"-"`
	// What is being downloaded, set before initDone is closed. audio is nil without a
	// separate audio stream, and video is nil when opening the stream failed.
	video, audio *hlsTrack

	// Stream selection
	StreamSelector *HLSStreamSelector `json:"-"`

	// Audio stream support
	HasAudioStream    bool                            `json:"-"`
	AudioPlaylistUrl  *atomic.String                  `json:"-"`
	AudioBaseUrl      *url.URL                        `json:"-"`
	AudioSegmentChan  chan SequencedSegment           `json:"-"`
	AudioBufferChan   chan SequencedBuffer            `json:"-"`
	AudioSegmentCache *hashmap.Map[string, time.Time] `json:"-"`
	audioWg           sync.WaitGroup
}

// Download records the stream until it ends (EXT-X-ENDLIST), until the tracker is
// stopped, or until ctx ends. It returns once everything received has been written.
func (st *StreamHLSTask) Download(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Cancel context when GraceFulStop is set so HTTP requests and selects unblock
	done := ctx.Done() // ctx itself is replaced below
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for !st.Global.GraceFulStop.Load() {
			select {
			case <-ticker.C:
			case <-done:
				return
			}
		}
		cancel()
	}()

	errGr, ctx := errgroup.WithContext(ctx)
	errGr.Go(func() error {
		err := st.getSegments(ctx)
		if err != nil {
			return fmt.Errorf("st.getSegments: %w", err)
		}
		return nil
	})
	errGr.Go(func() error {
		err := st.downloadSegments(ctx)
		if err != nil {
			return fmt.Errorf("st.downloadSegments: %w", err)
		}
		return nil
	})
	errGr.Go(func() error {
		err := guard(func() error { return st.mergeSegments(ctx) })
		if err != nil {
			return fmt.Errorf("st.mergeSegments: %w", err)
		}
		cancel() // the last segment is written, or the task was stopped
		return nil
	})
	errGr.Go(func() error {
		st.cleanUp(ctx)
		return nil
	})

	// Block until done
	st.Global.Add(1)
	defer st.Global.Done()
	st.Global.TotalThreads.Inc()
	defer st.Global.TotalThreads.Dec()
	err := errGr.Wait()
	st.audioWg.Wait()

	if err != nil {
		err = fmt.Errorf("errGr.Wait: %w", err)
	}
	if st.outputFile != nil {
		if closeErr := st.outputFile.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("outputFile.Close: %w", closeErr)
		}
	}
	return err
}

func (st *StreamHLSTask) Type() DownloadType {
	return st.TaskType
}

func (st *StreamHLSTask) Progress(sb *strings.Builder) error {
	fmt.Fprintf(sb, "%s\n", Truncate(st.FileLocation.Load(), 128, 0))
	fmt.Fprintf(sb, "Downloading stream: %s in data, %s in playtime and %d segments\n", humanize.Bytes(st.TaskStats.DownloadedBytes.Load()), (time.Duration(st.TaskStats.DownloadedDuration.Load()) * time.Millisecond).Round(time.Second).String(), st.TaskStats.DownloadedSegments.Load())
	return nil
}

// Snapshot returns the task's numbers as they are now.
func (st *StreamHLSTask) Snapshot() TaskSnapshot {
	return TaskSnapshot{
		Type:            st.TaskType,
		FileLocation:    st.FileLocation.Load(),
		DownloadedBytes: st.TaskStats.DownloadedBytes.Load(),
		Segments:        st.TaskStats.DownloadedSegments.Load(),
		Duration:        time.Duration(st.TaskStats.DownloadedDuration.Load()) * time.Millisecond,
		TotalDuration:   time.Duration(st.TaskStats.TotalDuration.Load()) * time.Millisecond,
		Missed:          st.TaskStats.MissedSegments.Load(),
	}
}

func (st *StreamHLSTask) ResetDelta() {
	// nothing? since i don't record per-tick data?
}

func NewStreamHLSTask(global *GlobalDownloadTracker, hClient *http.Client, playlistUrl, fileLocation string, saveSegments bool, opts ...gokhttp_requests.Option) (*StreamHLSTask, error) {
	// Strip known extensions - actual extension set after format detection
	fileLocation = strings.TrimSuffix(fileLocation, ".ts")
	fileLocation = strings.TrimSuffix(fileLocation, ".mp4")

	fileDir := filepath.Dir(fileLocation)
	err := os.MkdirAll(fileDir, os.ModePerm) //nolint:gosec // the umask of the user decides
	if err != nil {
		return nil, fmt.Errorf("os.MkdirAll: %w", err)
	}

	parsedUrl, err := url.Parse(playlistUrl)
	if err != nil {
		return nil, fmt.Errorf("url.Parse: %w", err)
	}

	pathSplit := strings.Split(parsedUrl.Path, "/")
	baseUrl := &url.URL{
		Scheme:     parsedUrl.Scheme,
		Opaque:     parsedUrl.Opaque,
		User:       parsedUrl.User,
		Host:       parsedUrl.Host,
		Path:       strings.Join(pathSplit[:len(pathSplit)-1], "/") + "/",
		OmitHost:   parsedUrl.OmitHost,
		ForceQuery: parsedUrl.ForceQuery,
		RawQuery:   parsedUrl.RawQuery,
		Fragment:   parsedUrl.Fragment,
	}

	result := &StreamHLSTask{
		Global:      global,
		HClient:     hClient,
		ReqOpts:     opts,
		TaskType:    DownloadTypeLiveHLS,
		TaskVersion: DownloadVersionV1,
		TaskStats: &StreamStats{
			DownloadedSegments: atomic.NewUint64(0),
			DownloadedDuration: atomic.NewInt64(0),
			DownloadedBytes:    atomic.NewUint64(0),
			TotalDuration:      atomic.NewInt64(0),
			MissedSegments:     atomic.NewUint64(0),
		},
		FileName:       atomic.NewString(filepath.Base(fileLocation)),
		FileLocation:   atomic.NewString(fileLocation),
		SegmentChan:    make(chan SequencedSegment),
		BufferChan:     make(chan SequencedBuffer),
		PlayListUrl:    atomic.NewString(playlistUrl),
		BaseUrl:        baseUrl,
		Opts:           opts,
		SegmentCache:   hashmap.New[string, time.Time](),
		keyCache:       hashmap.New[string, []byte](),
		SaveSegments:   saveSegments,
		segmentCounter: atomic.NewUint64(0),
		initDone:       make(chan struct{}),
	}
	global.Tasks.Set(fileLocation, result)
	return result, nil
}

func (st *StreamHLSTask) cleanUp(ctx context.Context) {
	select {
	case <-st.initDone:
	case <-ctx.Done():
		return
	}
	tickerClean := time.Tick(time.Minute)
	for {
		select {
		case <-ctx.Done():
			return
		case <-tickerClean:
			st.SegmentCache.Range(func(key string, val time.Time) bool {
				if time.Minute < time.Since(val) {
					st.SegmentCache.Del(key)
				}
				return true
			})
			if st.AudioSegmentCache != nil {
				st.AudioSegmentCache.Range(func(key string, val time.Time) bool {
					if time.Minute < time.Since(val) {
						st.AudioSegmentCache.Del(key)
					}
					return true
				})
			}
		}
	}
}

// initOutputFile creates the output file and muxer after format detection.
func (st *StreamHLSTask) initOutputFile() error {
	fileLocation := st.FileLocation.Load()
	var err error

	// Always output .ts regardless of source format
	fileLocation += ".ts"
	st.FileLocation.Store(fileLocation)
	st.FileName.Store(filepath.Base(fileLocation))

	f, err := os.OpenFile(fileLocation, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0666) //nolint:gosec // the umask of the user decides
	if err != nil {
		return fmt.Errorf("os.OpenFile: %w", err)
	}
	st.outputFile = f
	st.Muxer = NewStreamMuxer(f)

	if st.Format == StreamFormatFMP4 {
		st.FMP4Demuxer = NewFMP4Demuxer(st.Muxer)
	}

	return err
}

func (st *StreamHLSTask) mergeSegments(ctx context.Context) error {
	select {
	case <-st.initDone:
	case <-ctx.Done():
		return nil
	}
	if st.Format == StreamFormatFMP4 {
		return st.mergeFMP4Segments(ctx)
	}
	return st.mergeTSSegments(ctx)
}

// mergeTSSegments writes video and audio as they arrive.
func (st *StreamHLSTask) mergeTSSegments(ctx context.Context) error {
	output := &tsOutput{muxer: st.Muxer, damaged: st.damaged}
	video, audio := st.BufferChan, st.AudioBufferChan
	if !st.HasAudioStream {
		audio = nil
	}
	for video != nil || audio != nil {
		select {
		case <-ctx.Done():
			return nil
		case segment, ok := <-video:
			if ok {
				output.video = append(output.video, segment.Data)
			} else {
				video = nil // the stream ended
			}
		case segment, ok := <-audio:
			if ok {
				output.audio = append(output.audio, segment.Data)
			} else {
				audio = nil
			}
		}
		if err := output.write(video != nil, audio != nil); err != nil {
			return err
		}
	}
	return nil
}

// tsOutput holds segments back until the first one of both streams is there, because the
// output declares its streams before anything else.
type tsOutput struct {
	muxer        *StreamMuxer
	declared     bool
	video, audio [][]byte
	// damaged decides what a segment that can't be read means. It may be nil.
	damaged func(err error) error
}

// damaged is called for a segment that can't be read. A live recording goes on without it.
func (st *StreamHLSTask) damaged(err error) error {
	if !st.Limits.SkipFailed {
		return err
	}
	st.TaskStats.MissedSegments.Inc()
	return nil
}

// write writes the segments it holds, if it can. A stream that has ended isn't waited for.
func (o *tsOutput) write(videoRuns, audioRuns bool) error {
	if !o.declared {
		if (videoRuns && len(o.video) == 0) || (audioRuns && len(o.audio) == 0) {
			return nil
		}
		for _, held := range [][][]byte{o.video, o.audio} {
			if len(held) == 0 {
				continue
			}
			if err := guard(func() error { return o.muxer.AddStreams(bytes.NewBuffer(held[0])) }); err != nil {
				err = fmt.Errorf("muxer.AddStreams: %w", err)
				if o.damaged == nil || o.damaged(err) != nil {
					return err
				}
				// The next segment will tell what is in the stream.
				o.video, o.audio = nil, nil
				return nil
			}
		}
		o.declared = true
	}
	for _, data := range o.video {
		if err := guard(func() error { return o.muxer.Demuxer.Input(bytes.NewReader(data)) }); err != nil {
			err = fmt.Errorf("muxer.Demuxer.Input: %w", err)
			if o.damaged == nil || o.damaged(err) != nil {
				return err
			}
			o.muxer.resetDemuxer() // it stopped somewhere in the middle
		}
	}
	for _, data := range o.audio {
		// A damaged audio segment is skipped, it isn't worth losing the video for.
		_ = guard(func() error { return o.muxer.AudioDemuxer.Input(bytes.NewReader(data)) })
	}
	o.video, o.audio = nil, nil
	return o.muxer.Err()
}

// readFMP4 reads a segment. The parser finds nothing wrong with data that has no media in
// it at all, such as a web page.
func readFMP4(data []byte, read func([]byte) error) error {
	if !bytes.Contains(data, []byte("moof")) {
		return errors.New("not an fMP4 segment")
	}
	return guard(func() error { return read(data) })
}

func (st *StreamHLSTask) mergeFMP4Segments(ctx context.Context) error {
	// Process audio and video as they arrive — channels enforce per-stream ordering.
	// A channel that is closed is set to nil, which takes it out of the select.
	video, audio := st.BufferChan, st.AudioBufferChan
	if !st.HasAudioStream {
		audio = nil
	}
	for video != nil || audio != nil {
		select {
		case <-ctx.Done():
			return st.FMP4Demuxer.FlushAll()
		case newBuffer, ok := <-video:
			if !ok {
				video = nil
				continue
			}
			if err := readFMP4(newBuffer.Data, st.FMP4Demuxer.ProcessSegment); err != nil {
				if err = st.damaged(fmt.Errorf("FMP4Demuxer.ProcessSegment: %w", err)); err != nil {
					return err
				}
			}
			if err := st.Muxer.Err(); err != nil {
				return err
			}
		case newBuffer, ok := <-audio:
			if !ok {
				audio = nil
				continue
			}
			if err := readFMP4(newBuffer.Data, st.FMP4Demuxer.ProcessAudioSegment); err != nil {
				if err = st.damaged(fmt.Errorf("FMP4Demuxer.ProcessAudioSegment: %w", err)); err != nil {
					return err
				}
			}
		}
	}
	if err := st.FMP4Demuxer.FlushAll(); err != nil {
		return err
	}
	return st.Muxer.Err()
}

// trySend sends val on ch, unless ctx ends first. Download ends ctx for every reason there
// is to stop, so a receiver that is gone never leaves a sender waiting.
func trySend[T any](ctx context.Context, ch chan<- T, val T) bool {
	select {
	case ch <- val:
		return true
	case <-ctx.Done():
		return false
	}
}

// segmentFileName extracts a clean filename from a segment URI, stripping query params.
func segmentFileName(segmentURI string) string {
	parsed, err := url.Parse(segmentURI)
	if err != nil {
		return filepath.Base(segmentURI)
	}
	return filepath.Base(parsed.Path)
}

func buildURLFromBase(baseUrl *url.URL, path string) string {
	ref, err := url.Parse(path)
	if err != nil {
		return path
	}
	return baseUrl.ResolveReference(ref).String()
}
