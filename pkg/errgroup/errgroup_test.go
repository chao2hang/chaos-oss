package errgroup

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/avast/retry-go"
)

func TestOrderedGroupBeforeErrorReleasesStartToken(t *testing.T) {
	g, _ := NewOrderedGroupWithContext(context.Background(), 2, retry.Attempts(1))
	boom := errors.New("before failed")
	afterStarted := make(chan struct{})
	releaseAfter := make(chan struct{})
	afterErr := make(chan error, 1)

	g.GoWithLifecycle(Lifecycle{
		Before: func(context.Context) error {
			return boom
		},
		After: func(err error) {
			afterErr <- err
			close(afterStarted)
			<-releaseAfter
		},
	})
	<-afterStarted

	secondDone := make(chan struct{})
	go func() {
		g.GoWithLifecycle(Lifecycle{
			Do: func(context.Context) error { return nil },
		})
		close(secondDone)
	}()

	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		close(releaseAfter)
		t.Fatal("second GoWithLifecycle blocked: startChan token leaked after Before error")
	}

	close(releaseAfter)
	if err := g.Wait(); !errors.Is(err, boom) {
		t.Fatalf("Wait() error = %v, want %v", err, boom)
	}
	if err := <-afterErr; !errors.Is(err, boom) {
		t.Fatalf("After error = %v, want %v", err, boom)
	}
}

func TestOrderedGroupSemCancelReleasesStartToken(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	g, _ := NewOrderedGroupWithContext(ctx, 1, retry.Attempts(1))

	blocker := make(chan struct{})
	g.GoWithLifecycle(Lifecycle{
		Do: func(context.Context) error {
			<-blocker
			return nil
		},
	})

	// Wait until the first goroutine has acquired sem and released its
	// ordering token.
	deadline := time.Now().Add(time.Second)
	for len(g.startChan) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("first goroutine did not release start token")
		}
		time.Sleep(time.Millisecond)
	}

	secondDone := make(chan struct{})
	go func() {
		g.GoWithLifecycle(Lifecycle{
			Do: func(context.Context) error { return nil },
		})
		close(secondDone)
	}()

	// Wait until the second caller is blocked waiting for sem.
	deadline = time.Now().Add(time.Second)
	for len(g.startChan) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("second goroutine did not acquire start token")
		}
		time.Sleep(time.Millisecond)
	}

	cancel()
	select {
	case <-secondDone:
	case <-time.After(2 * time.Second):
		t.Fatal("second GoWithLifecycle did not return after context cancellation")
	}
	if got := len(g.startChan); got != 0 {
		t.Fatalf("startChan has %d leaked token(s), want 0", got)
	}

	close(blocker)
	_ = g.Wait()
}
