package op

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/pkg/singleflight"
)

func TestDoWithContextCancel(t *testing.T) {
	var g singleflight.Group[int]
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := doWithContext(ctx, &g, "key", func() (int, error) {
			close(started)
			<-release
			return 1, nil
		})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("singleflight function did not start")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("doWithContext() error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("doWithContext did not return after context cancellation")
	}
	close(release)
}
