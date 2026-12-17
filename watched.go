package gokhttp_download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	gokhttp_requests "github.com/BRUHItsABunny/gOkHttp/requests"
)

// getWatched sends a GET that can't hang: it fails when nothing arrives for longer than
// stall, whether that is the response or a part of its body. The time the caller takes
// between two reads doesn't count.
func getWatched(ctx context.Context, client *http.Client, address string, stall time.Duration, change func(*http.Request), opts ...gokhttp_requests.Option) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	req, err := gokhttp_requests.MakeGETRequest(ctx, address, opts...)
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("requests.MakeGETRequest: %w", err)
	}
	if change != nil {
		change(req)
	}
	timer := time.AfterFunc(stall, func() { cancel(fmt.Errorf("no data for %s", stall)) })
	resp, err := client.Do(req)
	timer.Stop()
	if err != nil {
		err = stalled(ctx, err)
		cancel(nil)
		return nil, fmt.Errorf("client.Do: %w", err)
	}
	resp.Body = &watchedBody{ReadCloser: resp.Body, ctx: ctx, cancel: cancel, timer: timer, stall: stall}
	return resp, nil
}

// watchedBody cancels its request when a read takes too long.
type watchedBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	timer  *time.Timer
	stall  time.Duration
}

func (b *watchedBody) Read(p []byte) (int, error) {
	b.timer.Reset(b.stall)
	n, err := b.ReadCloser.Read(p)
	b.timer.Stop()
	if err != nil && !errors.Is(err, io.EOF) {
		err = stalled(b.ctx, err)
	}
	return n, err
}

func (b *watchedBody) Close() error {
	b.timer.Stop()
	b.cancel(nil)
	return b.ReadCloser.Close()
}

// stalled returns why the request was canceled, if it was, and else err.
func stalled(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// errTooLarge is for a body that can't be what it should be.
var errTooLarge = errors.New("the response is too large")

// limitedBody fails once more than limit bytes were read.
type limitedBody struct {
	io.ReadCloser
	left int64
}

func (b *limitedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.left -= int64(n); b.left < 0 {
		return 0, errTooLarge
	}
	return n, err
}

// guard runs work and turns a panic in it into an error. The media parsers read whatever a
// server sends, and one that gives up on it must not take the program down.
func guard(work func() error) (err error) {
	defer func() {
		if cause := recover(); cause != nil {
			err = fmt.Errorf("panic: %v", cause)
		}
	}()
	return work()
}
