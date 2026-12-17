package gokhttp_download

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	gokhttp_responses "github.com/BRUHItsABunny/gOkHttp/responses"
	"github.com/cornelk/hashmap"
	"github.com/etherlabsio/go-m3u8/m3u8"
	"golang.org/x/sync/errgroup"
)

// HLSLimits bounds what a stream task asks of the server and of memory. A field that is 0
// has its default. Set it before Download.
type HLSLimits struct {
	// Segments is how many segments are downloaded at once, video and audio together. It is
	// also how many are in memory at most, for each of the two. Default 1.
	Segments int
	// Attempts is how often a segment or key is tried before the download fails. Default 3.
	Attempts int
	// RetryPause is the pause before the second attempt. It grows with every next one.
	// Default 500ms.
	RetryPause time.Duration
	// Stall is how long a request may go without data before it is tried again. Default 20s.
	Stall time.Duration
	// SkipFailed goes on after a segment that can't be downloaded, and counts it as missed.
	// It is meant for live streams, where giving up means losing everything that follows.
	SkipFailed bool
}

// maxResponse is far above any real playlist, key or segment, which are kept in memory.
const maxResponse = 512 << 20

func (l HLSLimits) withDefaults() HLSLimits {
	if l.Segments < 1 {
		l.Segments = 1
	}
	if l.Attempts < 1 {
		l.Attempts = 3
	}
	if l.RetryPause <= 0 {
		l.RetryPause = 500 * time.Millisecond
	}
	if l.Stall <= 0 {
		l.Stall = 20 * time.Second
	}
	return l
}

// hlsTrack is a media playlist that is being downloaded: the video, or separate audio.
// Each of its fields is used by one goroutine, except the channels and seen.
type hlsTrack struct {
	name string
	// url is where the playlist is, and base is where it came from after redirects. The
	// addresses in a playlist are relative to the playlist itself.
	url      string
	base     *url.URL
	playlist *m3u8.Playlist
	text     string

	// segments go from poll to fetch, and buffers from fetch to the merger. Each is closed
	// by its sender when the stream has ended.
	segments chan SequencedSegment
	buffers  chan SequencedBuffer
	seen     *hashmap.Map[string, time.Time]
	// listed is the playing time of all segments so far, in milliseconds.
	listed int64
}

// get requests a small resource of the stream, such as a playlist or a key.
func (st *StreamHLSTask) get(ctx context.Context, address string) ([]byte, *url.URL, error) {
	resp, err := getWatched(ctx, st.HClient, address, st.Limits.withDefaults().Stall, nil, st.Opts...)
	if err != nil {
		return nil, nil, err
	}
	resp.Body = &limitedBody{ReadCloser: resp.Body, left: maxResponse}
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		_ = resp.Body.Close()
		return nil, nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	data, err := gokhttp_responses.ResponseBytes(resp)
	if err != nil {
		return nil, nil, fmt.Errorf("responses.ResponseBytes: %w", err)
	}
	return data, resp.Request.URL, nil
}

// refresh downloads the playlist of a track.
func (st *StreamHLSTask) refresh(ctx context.Context, track *hlsTrack) error {
	data, base, err := st.get(ctx, track.url)
	if err != nil {
		return fmt.Errorf("the %s playlist: %w", track.name, err)
	}
	if string(data) == track.text {
		return nil
	}
	playlist, err := m3u8.ReadString(string(data))
	if err != nil {
		return fmt.Errorf("m3u8.ReadString: %w", err)
	}
	track.playlist, track.text, track.base = playlist, string(data), base
	return nil
}

// refreshNow is refresh for a playlist that can't be missed.
func (st *StreamHLSTask) refreshNow(ctx context.Context, track *hlsTrack) error {
	return st.retry(ctx, func() error { return st.refresh(ctx, track) })
}

// getSegments finds the playlists of the stream and hands out their segments.
func (st *StreamHLSTask) getSegments(ctx context.Context) error {
	err := st.open(ctx)
	close(st.initDone) // also after an error: the others wait for it, and find no video
	if err != nil {
		return err
	}
	if st.audio != nil {
		st.audioWg.Add(1)
		go func() {
			defer st.audioWg.Done()
			st.poll(ctx, st.audio)
		}()
	}
	st.poll(ctx, st.video)
	return nil
}

// open picks the playlists to download and prepares the output for what is in them.
func (st *StreamHLSTask) open(ctx context.Context) error {
	return guard(func() error { return st.openTracks(ctx) })
}

func (st *StreamHLSTask) openTracks(ctx context.Context) error {
	video := &hlsTrack{name: "video", url: st.PlayListUrl.Load(), segments: st.SegmentChan, buffers: st.BufferChan, seen: st.SegmentCache}
	if err := st.refreshNow(ctx, video); err != nil {
		return err
	}
	var audio *hlsTrack
	if video.playlist.IsMaster() {
		var err error
		if audio, err = st.openMaster(ctx, video); err != nil {
			return err
		}
	}

	st.Format = StreamFormatTS
	if findMapItem(video.playlist) != nil {
		st.Format = StreamFormatFMP4
	}
	if err := st.initOutputFile(); err != nil {
		return fmt.Errorf("initOutputFile: %w", err)
	}
	if st.Format == StreamFormatFMP4 {
		if err := st.loadInit(ctx, video, st.FMP4Demuxer.SetInitSegment); err != nil {
			return err
		}
		if audio != nil {
			if err := st.loadInit(ctx, audio, st.FMP4Demuxer.SetAudioInitSegment); err != nil {
				return err
			}
		}
	}
	st.HasAudioStream = audio != nil
	st.video, st.audio = video, audio
	return nil
}

// openMaster replaces the master playlist of video with the one of the chosen quality. It
// returns the separate audio that goes with it, nil when there is none.
func (st *StreamHLSTask) openMaster(ctx context.Context, video *hlsTrack) (*hlsTrack, error) {
	variant, rendition, err := st.choose(video.playlist)
	if err != nil {
		return nil, err
	}
	var audio *hlsTrack
	if rendition != nil {
		st.AudioSegmentChan = make(chan SequencedSegment)
		st.AudioBufferChan = make(chan SequencedBuffer)
		st.AudioSegmentCache = hashmap.New[string, time.Time]()
		audio = &hlsTrack{name: "audio", url: buildURLFromBase(video.base, *rendition.URI),
			segments: st.AudioSegmentChan, buffers: st.AudioBufferChan, seen: st.AudioSegmentCache}
		if err = st.refreshNow(ctx, audio); err != nil {
			return nil, err
		}
	}
	video.url = buildURLFromBase(video.base, variant.URI)
	if err = st.refreshNow(ctx, video); err != nil {
		return nil, err
	}
	if video.playlist.IsMaster() {
		return nil, errors.New("the master playlist points at another master playlist")
	}
	return audio, nil
}

// choose picks the quality the user asked for, and the audio that goes with it. rendition
// is nil when the audio is in the video segments.
func (st *StreamHLSTask) choose(master *m3u8.Playlist) (variant *m3u8.PlaylistItem, rendition *HLSAudioRendition, err error) {
	variants, renditions, err := sortHLSPlaylist(master)
	if err != nil {
		return nil, nil, fmt.Errorf("sortHLSPlaylist: %w", err)
	}
	selector := HLSStreamSelector{}
	if st.StreamSelector != nil {
		selector = *st.StreamSelector
	}
	variant = variants[max(min(selector.VideoIndex, len(variants)-1), 0)].PlaylistItem
	if variant.Bandwidth == 0 {
		return nil, nil, errors.New("stream can't have 0 bandwidth")
	}
	if variant.Audio == nil {
		return variant, nil, nil
	}
	var matching []HLSAudioRendition
	for _, candidate := range renditions {
		if candidate.GroupID == *variant.Audio {
			matching = append(matching, candidate)
		}
	}
	if len(matching) == 0 {
		return variant, nil, nil
	}
	return variant, &matching[max(min(selector.AudioIndex, len(matching)-1), 0)], nil
}

// loadInit downloads the init segment (EXT-X-MAP) of a track, if it has one.
func (st *StreamHLSTask) loadInit(ctx context.Context, track *hlsTrack, set func([]byte)) error {
	item := findMapItem(track.playlist)
	if item == nil {
		return nil
	}
	var data []byte
	err := st.retry(ctx, func() (err error) {
		data, _, err = st.get(ctx, buildURLFromBase(track.base, item.URI))
		return err
	})
	if err != nil {
		return fmt.Errorf("the %s init segment: %w", track.name, err)
	}
	set(data)
	if st.SaveSegments {
		return st.saveSegment("init_"+track.name+".mp4", data)
	}
	return nil
}

// findMapItem iterates playlist items looking for a *m3u8.MapItem (EXT-X-MAP).
func findMapItem(playList *m3u8.Playlist) *m3u8.MapItem {
	for _, item := range playList.Items {
		if mapItem, ok := item.(*m3u8.MapItem); ok {
			return mapItem
		}
	}
	return nil
}

// poll hands out the segments of a track, and reloads its playlist until that has an end.
func (st *StreamHLSTask) poll(ctx context.Context, track *hlsTrack) {
	reload := time.Second
	if track.playlist.Target > 0 {
		reload = time.Duration(track.playlist.Target) * time.Second
	}
	ticker := time.NewTicker(reload)
	defer ticker.Stop()
	for {
		st.countSegments(track)
		if !st.dispatchSegments(ctx, track) {
			return
		}
		if !track.playlist.IsLive() {
			close(track.segments) // EXT-X-ENDLIST: nothing more will be listed
			return
		}
		for before := track.text; track.text == before; {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// It may work again next time, also when what came was not a playlist.
				_ = guard(func() error { return st.refresh(ctx, track) })
			}
		}
	}
}

// countSegments adds up the playing time of the segments that are about to be
// dispatched. When the playlist has an end, the sum is the length of the stream.
func (st *StreamHLSTask) countSegments(track *hlsTrack) {
	for _, segment := range track.playlist.Segments() {
		if _, seen := track.seen.Get(segment.Segment); !seen {
			track.listed += int64(segment.Duration * 1000)
		}
	}
	// Audio plays alongside the video, so only the video counts.
	if track == st.video && !track.playlist.IsLive() {
		st.TaskStats.TotalDuration.Store(track.listed)
	}
}

// dispatchSegments walks the playlist items in order, tracking the active
// EXT-X-KEY, and sends on each segment that was not listed before. It returns false if it
// was stopped.
func (st *StreamHLSTask) dispatchSegments(ctx context.Context, track *hlsTrack) bool {
	var currentKey *m3u8.KeyItem
	number := track.playlist.Sequence
	for _, item := range track.playlist.Items {
		if key, ok := item.(*m3u8.KeyItem); ok {
			currentKey = key
			continue
		}
		segment, ok := item.(*m3u8.SegmentItem)
		if !ok {
			continue
		}
		if _, seen := track.seen.Get(segment.Segment); !seen {
			next := SequencedSegment{MSN: number, Segment: segment, Key: buildEncryptionInfo(currentKey, track.base, number),
				url: buildURLFromBase(track.base, segment.Segment)}
			if !trySend(ctx, track.segments, next) {
				return false
			}
		}
		number++
		// Mark it as seen now, since its download can take longer than the next reload. Do
		// so every time it is listed: cleanUp forgets old entries, and a segment that is
		// still in a long playlist would be downloaded again.
		track.seen.Set(segment.Segment, time.Now())
	}
	return true
}

// downloadSegments downloads the segments of both tracks.
func (st *StreamHLSTask) downloadSegments(ctx context.Context) error {
	select {
	case <-st.initDone:
	case <-ctx.Done():
		return nil
	}
	if st.video == nil {
		return nil // opening the stream failed, getSegments returns why
	}
	slots := make(chan struct{}, st.Limits.withDefaults().Segments)
	tracks, ctx := errgroup.WithContext(ctx)
	tracks.Go(func() error { return st.fetch(ctx, st.video, slots) })
	if st.audio != nil {
		tracks.Go(func() error { return st.fetch(ctx, st.audio, slots) })
	}
	return tracks.Wait()
}

// fetchedSegment is a segment whose download has begun. data and err are written before
// done is closed, and only read after.
type fetchedSegment struct {
	SequencedSegment
	done chan struct{}
	data []byte
	err  error
}

// fetch downloads the segments of a track, several at once, and passes them on in order.
// slots is how many requests may run at once, shared with the other track.
func (st *StreamHLSTask) fetch(ctx context.Context, track *hlsTrack, slots chan struct{}) error {
	ctx, cancel := context.WithCancel(ctx)
	var requests sync.WaitGroup
	defer requests.Wait()
	defer cancel()

	// A segment is begun once there is room for it here, which bounds what is kept in
	// memory. With the one that is being passed on, that makes cap(slots).
	inOrder := make(chan *fetchedSegment, cap(slots)-1)
	requests.Add(1)
	go func() {
		defer requests.Done()
		defer close(inOrder)
		for {
			var next SequencedSegment
			var more bool
			select {
			case next, more = <-track.segments:
			case <-ctx.Done():
			}
			if !more {
				return
			}
			segment := &fetchedSegment{SequencedSegment: next, done: make(chan struct{})}
			select {
			case inOrder <- segment:
			case <-ctx.Done():
				return
			}
			segment.err = st.loadKey(ctx, next.Key)
			requests.Add(1)
			go func() {
				defer requests.Done()
				defer close(segment.done)
				if err := guard(func() error { st.fetchSegment(ctx, segment, slots); return nil }); err != nil {
					segment.err = err
				}
			}()
		}
	}()

	for segment := range inOrder {
		select {
		case <-segment.done:
		case <-ctx.Done():
			return nil
		}
		if segment.err != nil && st.Limits.SkipFailed && ctx.Err() == nil {
			st.TaskStats.MissedSegments.Inc()
			continue
		}
		if segment.err != nil {
			return fmt.Errorf("%s segment %s: %w", track.name, segment.Segment.Segment, segment.err)
		}
		if passed, err := st.passOn(ctx, track, segment); err != nil || !passed {
			return err
		}
	}
	if ctx.Err() == nil {
		close(track.buffers)
	}
	return nil
}

// passOn counts a finished segment and gives it to the merger. It returns false when the
// task is being stopped.
func (st *StreamHLSTask) passOn(ctx context.Context, track *hlsTrack, segment *fetchedSegment) (bool, error) {
	size := uint64(len(segment.data))
	st.TaskStats.DownloadedSegments.Inc()
	st.TaskStats.DownloadedBytes.Add(size)
	if track == st.video {
		st.TaskStats.DownloadedDuration.Add(int64(segment.Segment.Duration * 1000)) // milliseconds
	}
	st.Global.TotalBytes.Add(size)
	st.Global.DownloadedBytes.Add(size)
	if st.SaveSegments {
		if err := st.saveSegment(track.name+"_"+segmentFileName(segment.Segment.Segment), segment.data); err != nil {
			return false, err
		}
	}
	return trySend(ctx, track.buffers, SequencedBuffer{MSN: segment.MSN, Data: segment.data}), nil
}

// fetchSegment downloads and decrypts one segment. Transport errors and non-2xx responses
// are retried, with a growing pause.
func (st *StreamHLSTask) fetchSegment(ctx context.Context, segment *fetchedSegment, slots chan struct{}) {
	if segment.err != nil {
		return // there is no key for it
	}
	segment.err = st.retry(ctx, func() error {
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		data, _, err := st.get(ctx, segment.url)
		<-slots
		segment.data = data
		return err
	})
	if segment.err == nil {
		segment.data, segment.err = st.decryptSegment(ctx, segment.data, segment.Key)
	}
}

// retry calls request until it works, as often as the limits allow.
func (st *StreamHLSTask) retry(ctx context.Context, request func() error) error {
	limits := st.Limits.withDefaults()
	for attempt := 1; ; attempt++ {
		err := request()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if attempt >= limits.Attempts {
			return fmt.Errorf("after %d attempts: %w", attempt, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * limits.RetryPause):
		}
	}
}

// loadKey gets the key of a segment before its download begins, so that segments which
// are downloaded at the same time don't all ask for it.
func (st *StreamHLSTask) loadKey(ctx context.Context, key *EncryptionInfo) error {
	if key == nil || key.KeyURI == "" {
		return nil // decryptSegment reports a key that should be there
	}
	return st.retry(ctx, func() error {
		if _, err := st.fetchKey(ctx, key.KeyURI); err != nil {
			return fmt.Errorf("fetchKey: %w", err)
		}
		return nil
	})
}

func (st *StreamHLSTask) saveSegment(name string, data []byte) error {
	name = fmt.Sprintf("%06d_%s", st.segmentCounter.Inc(), name)
	if err := os.WriteFile(filepath.Join(filepath.Dir(st.FileLocation.Load()), name), data, 0o600); err != nil {
		return fmt.Errorf("os.WriteFile: %w", err)
	}
	return nil
}
