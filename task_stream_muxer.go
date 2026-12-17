package gokhttp_download

import (
	"bytes"
	"fmt"

	"os"

	"github.com/BRUHItsABunny/gomedia/go-mpeg2"
)

type StreamMuxer struct {
	F       *os.File
	Muxer   *mpeg2.TSMuxer
	Demuxer *mpeg2.TSDemuxer
	// AudioDemuxer reads a separate audio stream. It can't share Demuxer, because the two
	// streams are numbered independently and often use the same packet ID.
	AudioDemuxer *mpeg2.TSDemuxer
	Streams      map[mpeg2.TS_STREAM_TYPE]uint16
	err          error
}

func NewStreamMuxer(f *os.File) *StreamMuxer {
	result := &StreamMuxer{
		F:            f,
		Muxer:        mpeg2.NewTSMuxer(),
		Demuxer:      mpeg2.NewTSDemuxer(),
		AudioDemuxer: mpeg2.NewTSDemuxer(),
		Streams:      map[mpeg2.TS_STREAM_TYPE]uint16{},
	}

	result.Muxer.OnPacket = result.Mux
	result.Demuxer.OnFrame = result.Demux
	result.AudioDemuxer.OnFrame = result.Demux

	return result
}

// resetDemuxer forgets a segment that could only be read in part.
func (m *StreamMuxer) resetDemuxer() {
	m.Demuxer = mpeg2.NewTSDemuxer()
	m.Demuxer.OnFrame = m.Demux
}

// AddStreams declares the streams found in a segment. Video comes first when there is
// any. It reads buf to the end, so the segment still has to be passed to a demuxer.
func (m *StreamMuxer) AddStreams(buf *bytes.Buffer) error {
	tsPremuxer := mpeg2.NewTSDemuxer()
	videoAdded := len(m.Streams) > 0
	var audioSeen []mpeg2.TS_STREAM_TYPE
	tsPremuxer.OnFrame = func(cid mpeg2.TS_STREAM_TYPE, frame []byte, pts uint64, dts uint64) {
		if _, ok := m.Streams[cid]; ok {
			return
		}
		switch cid {
		case mpeg2.TS_STREAM_AAC, mpeg2.TS_STREAM_AUDIO_MPEG1, mpeg2.TS_STREAM_AUDIO_MPEG2:
			if !videoAdded {
				audioSeen = append(audioSeen, cid)
				return
			}
		default:
			videoAdded = true
		}
		m.Streams[cid] = m.Muxer.AddStream(cid)
	}
	err := tsPremuxer.Input(buf)
	if err != nil {
		return fmt.Errorf("tsPremuxer.Input: %w", err)
	}
	for _, cid := range audioSeen {
		// Only reached by audio that came before the video, or without any.
		if _, ok := m.Streams[cid]; !ok {
			m.Streams[cid] = m.Muxer.AddStream(cid)
		}
	}
	return nil
}

func (m *StreamMuxer) Mux(pkg []byte) {
	if m.err != nil {
		return // the file already has a gap
	}
	if _, err := m.F.Write(pkg); err != nil {
		m.err = fmt.Errorf("result.F.Write: %w", err)
	}
}

// Err returns the first error that writing gave, such as a full disk. The demuxers call
// back into the muxer and can't return it themselves. Like the rest of the muxer, it is
// for the goroutine that feeds it.
func (m *StreamMuxer) Err() error { return m.err }

func (m *StreamMuxer) Demux(cid mpeg2.TS_STREAM_TYPE, frame []byte, pts uint64, dts uint64) {
	streamId, ok := m.Streams[cid]
	if !ok {
		return
	}

	if err := m.Muxer.Write(streamId, frame, pts, dts); err != nil && m.err == nil {
		m.err = fmt.Errorf("result.Muxer.Write: %w", err)
	}
}
