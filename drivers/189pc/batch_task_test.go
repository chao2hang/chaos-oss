package _189pc

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWaitBatchTaskCanceledBeforePoll(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := 0
	err := waitBatchTaskWithContext(ctx, "DELETE", "task-1", time.Second, time.Minute,
		func(context.Context) (*BatchTaskStateResp, error) {
			calls++
			return &BatchTaskStateResp{TaskStatus: 4}, nil
		}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("expected no status polls after cancellation, got %d", calls)
	}
}

func TestWaitBatchTaskStopsOnContextDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := waitBatchTaskWithContext(ctx, "DELETE", "task-1", time.Hour, 0,
		func(context.Context) (*BatchTaskStateResp, error) {
			return &BatchTaskStateResp{TaskStatus: 1}, nil
		}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("wait did not honor deadline promptly: %s", elapsed)
	}
}

func TestWaitBatchTaskBoundedByTimeout(t *testing.T) {
	start := time.Now()
	err := waitBatchTaskWithContext(context.Background(), "COPY", "task-2", time.Hour, 30*time.Millisecond,
		func(context.Context) (*BatchTaskStateResp, error) {
			return &BatchTaskStateResp{TaskStatus: 1}, nil
		}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("wait did not honor internal timeout promptly: %s", elapsed)
	}
}

func TestWaitBatchTaskSuccessAndConflict(t *testing.T) {
	ctx := context.Background()
	err := waitBatchTaskWithContext(ctx, "DELETE", "task-3", time.Millisecond, time.Second,
		func(context.Context) (*BatchTaskStateResp, error) {
			return &BatchTaskStateResp{TaskStatus: 4}, nil
		}, nil)
	if err != nil {
		t.Fatalf("expected nil for completed task, got %v", err)
	}

	err = waitBatchTaskWithContext(ctx, "DELETE", "task-4", time.Millisecond, time.Second,
		func(context.Context) (*BatchTaskStateResp, error) {
			return &BatchTaskStateResp{TaskStatus: 2}, nil
		}, nil)
	if !errors.Is(err, ErrIsConflict) {
		t.Fatalf("expected ErrIsConflict, got %v", err)
	}
}

func TestWaitBatchTaskContextExportedHonorsCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	y := &Cloud189PC{}
	if err := y.WaitBatchTaskContext(ctx, "DELETE", "task-5", time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}
