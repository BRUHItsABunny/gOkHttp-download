package gokhttp_download

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/BRUHItsABunny/gomedia/go-codec"
	mp4 "github.com/BRUHItsABunny/gomedia/go-mp4"
	mpeg2 "github.com/BRUHItsABunny/gomedia/go-mpeg2"
)

// initialTSDelay is the initial timestamp offset added to all PTS/DTS
// when writing to MPEG-TS, matching ffmpeg's default mux delay.
// This gives the decoder time to buffer before playback starts and
// ensures the initial PCR is non-zero for proper player compatibility.
const initialTSDelay = 1400 // milliseconds, matching ffmpeg's default

var mp4CodecToTSStream = map[mp4.MP4_CODEC_TYPE]mpeg2.TS_STREAM_TYPE{
	mp4.MP4_CODEC_H264: mpeg2.TS_STREAM_H264,
	mp4.MP4_CODEC_H265: mpeg2.TS_STREAM_H265,
	mp4.MP4_CODEC_AAC:  mpeg2.TS_STREAM_AAC,
	mp4.MP4_CODEC_MP2:  mpeg2.TS_STREAM_AUDIO_MPEG1,
	mp4.MP4_CODEC_MP3:  mpeg2.TS_STREAM_AUDIO_MPEG2,
}

type fmp4TrackState struct {
	initialized bool
}

type pendingPacket struct {
	streamId uint16
	data     []byte
	pts      uint64
	dts      uint64
	isVideo  bool
}

type FMP4Demuxer struct {
	Muxer            *StreamMuxer
	InitSegment      []byte
	AudioInitSegment []byte
	video            fmp4TrackState
	audio            fmp4TrackState
	seenKeyframe     bool
	origin           uint64
	originSet        bool
	streamsReady     bool

	pending     []pendingPacket
	hasAudio    bool
	hasVideo    bool
	maxAudioDts uint64
	maxVideoDts uint64

	mu sync.Mutex
}

func NewFMP4Demuxer(muxer *StreamMuxer) *FMP4Demuxer {
	d := &FMP4Demuxer{Muxer: muxer}
	// Apply initial TS delay for player compatibility
	d.Muxer.Muxer.RebaseTimestamps(initialTSDelay)
	return d
}

func (d *FMP4Demuxer) SetInitSegment(data []byte) {
	d.InitSegment = data
	d.tryRegisterStreams()
}

func (d *FMP4Demuxer) SetAudioInitSegment(data []byte) {
	d.AudioInitSegment = data
	d.tryRegisterStreams()
}

func (d *FMP4Demuxer) tryRegisterStreams() {
	if d.streamsReady || d.InitSegment == nil || d.AudioInitSegment == nil {
		return
	}
	for _, initData := range [][]byte{d.InitSegment, d.AudioInitSegment} {
		reader := bytes.NewReader(initData)
		demuxer := mp4.CreateMp4Demuxer(reader)
		infos, err := demuxer.ReadHead()
		if err != nil {
			continue
		}
		for _, info := range infos {
			tsType, ok := mp4CodecToTSStream[info.Cid]
			if !ok {
				continue
			}
			if _, exists := d.Muxer.Streams[tsType]; !exists {
				streamId := d.Muxer.Muxer.AddStream(tsType)
				d.Muxer.Streams[tsType] = streamId
			}
		}
	}
	d.video.initialized = true
	d.audio.initialized = true
	d.streamsReady = true
}

func (d *FMP4Demuxer) ensureStreams(infos []mp4.TrackInfo) {
	for _, info := range infos {
		tsType, ok := mp4CodecToTSStream[info.Cid]
		if !ok {
			continue
		}
		if _, exists := d.Muxer.Streams[tsType]; !exists {
			streamId := d.Muxer.Muxer.AddStream(tsType)
			d.Muxer.Streams[tsType] = streamId
		}
	}
}

func (d *FMP4Demuxer) flushInterleaved() error {
	if len(d.pending) == 0 {
		return nil
	}

	sort.SliceStable(d.pending, func(i, j int) bool {
		return d.pending[i].dts < d.pending[j].dts
	})

	var flushUpTo uint64
	if d.hasAudio && d.hasVideo {
		flushUpTo = d.maxAudioDts
		if d.maxVideoDts < flushUpTo {
			flushUpTo = d.maxVideoDts
		}
	} else {
		if d.AudioInitSegment == nil {
			flushUpTo = d.maxVideoDts
		} else {
			return nil
		}
	}

	writeIdx := 0
	for i, pkt := range d.pending {
		if pkt.dts > flushUpTo {
			break
		}
		if err := d.Muxer.Muxer.Write(pkt.streamId, pkt.data, pkt.pts, pkt.dts); err != nil {
			return fmt.Errorf("tsMuxer.Write: %w", err)
		}
		writeIdx = i + 1
	}

	if writeIdx > 0 {
		d.pending = d.pending[writeIdx:]
		d.hasAudio, d.hasVideo = false, false
		d.maxAudioDts, d.maxVideoDts = 0, 0
		for _, pkt := range d.pending {
			d.seen(pkt.isVideo, pkt.dts)
		}
	}
	return nil
}

// seen keeps how far the pending packets of a kind go.
func (d *FMP4Demuxer) seen(isVideo bool, dts uint64) {
	if isVideo {
		d.hasVideo, d.maxVideoDts = true, max(d.maxVideoDts, dts)
	} else {
		d.hasAudio, d.maxAudioDts = true, max(d.maxAudioDts, dts)
	}
}

func (d *FMP4Demuxer) FlushAll() error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if len(d.pending) == 0 {
		return nil
	}

	sort.SliceStable(d.pending, func(i, j int) bool {
		return d.pending[i].dts < d.pending[j].dts
	})

	for _, pkt := range d.pending {
		if err := d.Muxer.Muxer.Write(pkt.streamId, pkt.data, pkt.pts, pkt.dts); err != nil {
			return fmt.Errorf("tsMuxer.Write: %w", err)
		}
	}
	d.pending = d.pending[:0]
	d.hasAudio = false
	d.hasVideo = false
	return nil
}

func (d *FMP4Demuxer) processSegment(initData, segmentData []byte, state *fmp4TrackState) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	initReader := bytes.NewReader(initData)
	segReader := bytes.NewReader(segmentData)
	concat, err := mp4.NewConcatReadSeeker([]io.ReadSeeker{initReader, segReader})
	if err != nil {
		return fmt.Errorf("mp4.NewConcatReadSeeker: %w", err)
	}

	demuxer := mp4.CreateMp4Demuxer(concat)
	infos, err := demuxer.ReadHead()
	if err != nil {
		return fmt.Errorf("demuxer.ReadHead: %w", err)
	}

	if !state.initialized {
		d.ensureStreams(infos)
		state.initialized = true
	}

	for {
		pkt, err := demuxer.ReadPacket()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return fmt.Errorf("demuxer.ReadPacket: %w", err)
		}

		streamId, ok := d.Muxer.Streams[mp4CodecToTSStream[pkt.Cid]]
		if _, known := mp4CodecToTSStream[pkt.Cid]; !known || !ok {
			continue
		}
		isVideo := pkt.Cid == mp4.MP4_CODEC_H264 || pkt.Cid == mp4.MP4_CODEC_H265
		if isVideo && !d.seenKeyframe {
			if !isKeyframe(pkt) {
				continue
			}
			d.seenKeyframe = true
		}
		if !d.place(isVideo, pkt.Dts) {
			continue
		}
		dts := pkt.Dts - d.origin
		d.pending = append(d.pending, pendingPacket{streamId: streamId, data: pkt.Data, pts: pkt.Pts - d.origin, dts: dts, isVideo: isVideo})
		d.seen(isVideo, dts)
	}

	return d.flushInterleaved()
}

func isKeyframe(packet *mp4.AVPacket) bool {
	if packet.Cid == mp4.MP4_CODEC_H264 {
		return codec.IsH264IDRFrame(packet.Data)
	}
	return codec.IsH265IDRFrame(packet.Data)
}

// maxLead is how much earlier than the picture sound can begin, in milliseconds. With more,
// the times of the stream have started over.
const maxLead = 10_000

// place makes the first packet the begin of the recording. It returns false for sound from
// before that, which has no place in it.
func (d *FMP4Demuxer) place(isVideo bool, dts uint64) bool {
	if !d.originSet {
		d.origin, d.originSet = dts, true
	}
	return isVideo || dts >= d.origin || d.origin-dts > maxLead
}

func (d *FMP4Demuxer) ProcessSegment(segmentData []byte) error {
	return d.processSegment(d.InitSegment, segmentData, &d.video)
}

func (d *FMP4Demuxer) ProcessAudioSegment(segmentData []byte) error {
	initData := d.AudioInitSegment
	if initData == nil {
		initData = d.InitSegment
	}
	return d.processSegment(initData, segmentData, &d.audio)
}
