package gokhttp_download

import (
	"context"
	"strings"
	"time"
)

// DownloadType x ENUM(Threaded, LiveHLS)
//
//go:generate go-enum --marshal --ptr
type DownloadType int

// DownloadVersion x ENUM(v1)
type DownloadVersion int

type DownloadTask interface {
	Download(ctx context.Context) error
	Type() DownloadType
	Progress(sb *strings.Builder) error
	ResetDelta()
}

// TaskSnapshot is the state of a task at one moment, in plain values. Use it to draw your
// own progress display: reading it changes nothing, so it can be read at any rate.
type TaskSnapshot struct {
	Type DownloadType
	// FileLocation is the file being written. A stream task adds its extension once it runs.
	FileLocation string
	// DownloadedBytes includes what an earlier run had already downloaded.
	DownloadedBytes uint64
	// TotalBytes is 0 when the size is unknown, which it always is for a live stream.
	TotalBytes uint64
	// Segments and Duration are only set for streams. Duration is playing time.
	Segments uint64
	Duration time.Duration
	// TotalDuration is the length of the stream, 0 for as long as its end isn't known.
	TotalDuration time.Duration
	// Missed is how many segments of a stream could not be downloaded and were skipped.
	Missed uint64
}

// Snapshotter is implemented by every task of this package.
type Snapshotter interface {
	Snapshot() TaskSnapshot
}
