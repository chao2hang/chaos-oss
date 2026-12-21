package stream_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/stream"
	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
)

type blockingReadCloser struct {
	startedOnce sync.Once
	closeOnce   sync.Once
	started     chan struct{}
	closed      chan struct{}
}

func newBlockingReadCloser() *blockingReadCloser {
	return &blockingReadCloser{
		started: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (r *blockingReadCloser) Read([]byte) (int, error) {
	r.startedOnce.Do(func() { close(r.started) })
	<-r.closed
	return 0, io.ErrClosedPipe
}

func (r *blockingReadCloser) Close() error {
	r.closeOnce.Do(func() { close(r.closed) })
	return nil
}

func waitReadStarted(t *testing.T, br *blockingReadCloser, done <-chan error) {
	t.Helper()
	select {
	case <-br.started:
	case err := <-done:
		t.Fatalf("operation returned before blocking read: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not start reading")
	}
}

func waitResult(t *testing.T, done <-chan error) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(2 * time.Second):
		t.Fatal("operation did not return after context cancellation")
		return nil
	}
}

func TestCacheFullAndWriterCancel(t *testing.T) {
	for _, size := range []int64{10, -1} {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			br := newBlockingReadCloser()
			f := &stream.FileStream{
				Ctx:    ctx,
				Obj:    &model.Object{Size: size},
				Reader: br,
			}
			defer f.Close()

			done := make(chan error, 1)
			go func() {
				_, err := f.CacheFullAndWriter(nil, nil)
				done <- err
			}()

			waitReadStarted(t, br, done)
			cancel()
			if err := waitResult(t, done); !errors.Is(err, context.Canceled) {
				t.Fatalf("CacheFullAndWriter() error = %v, want context.Canceled", err)
			}
		})
	}
}

func TestRangeReadCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	br := newBlockingReadCloser()
	f := &stream.FileStream{
		Ctx:    ctx,
		Obj:    &model.Object{Size: 10},
		Reader: br,
	}
	defer f.Close()

	done := make(chan error, 1)
	go func() {
		_, err := f.RangeRead(http_range.Range{Start: 0, Length: 5})
		done <- err
	}()

	waitReadStarted(t, br, done)
	cancel()
	if err := waitResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("RangeRead() error = %v, want context.Canceled", err)
	}
}

func TestStreamSectionReaderCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	br := newBlockingReadCloser()
	f := &stream.FileStream{
		Ctx:    ctx,
		Obj:    &model.Object{Size: 16},
		Reader: br,
	}
	defer f.Close()

	sr, err := stream.NewStreamSectionReader(f, 4, nil)
	if err != nil {
		t.Fatalf("NewStreamSectionReader() error = %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := sr.GetSectionReader(0, 4)
		done <- err
	}()

	waitReadStarted(t, br, done)
	cancel()
	if err := waitResult(t, done); !errors.Is(err, context.Canceled) {
		t.Fatalf("GetSectionReader() error = %v, want context.Canceled", err)
	}
}
