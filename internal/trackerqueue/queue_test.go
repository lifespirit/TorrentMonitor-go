package trackerqueue

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestFIFOCoalescingAndIndependentTrackers(t *testing.T) {
	var q Queue
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	started := make(chan string, 8)
	release := make(chan struct{})
	var calls atomic.Int32
	first, err := q.Submit(ctx, "a", "1", func(ctx context.Context) (any, error) {
		calls.Add(1)
		started <- "a1"
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return 42, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-started; got != "a1" {
		t.Fatal(got)
	}
	duplicate, err := q.Submit(ctx, "a", "1", func(context.Context) (any, error) {
		calls.Add(100)
		return nil, nil
	})
	if err != nil || duplicate != first {
		t.Fatalf("duplicate was not coalesced: %v", err)
	}
	second, _ := q.Submit(ctx, "a", "2", func(context.Context) (any, error) {
		started <- "a2"
		return nil, nil
	})
	third, _ := q.Submit(ctx, "a", "3", func(context.Context) (any, error) {
		started <- "a3"
		return nil, nil
	})
	other, _ := q.Submit(ctx, "b", "1", func(context.Context) (any, error) {
		started <- "b1"
		return nil, nil
	})
	select {
	case got := <-started:
		if got != "b1" {
			t.Fatalf("same tracker overlapped: %s", got)
		}
	case <-ctx.Done():
		t.Fatal("independent tracker did not start")
	}
	select {
	case got := <-started:
		t.Fatalf("same tracker overlapped: %s", got)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	for _, want := range []string{"a2", "a3"} {
		select {
		case got := <-started:
			if got != want {
				t.Fatalf("FIFO: %s, want %s", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for _, f := range []*Future{first, duplicate, second, third, other} {
		if _, err := f.Wait(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("duplicate executed: calls=%d", calls.Load())
	}
}

func TestCancelOneCallerDoesNotCancelSharedWork(t *testing.T) {
	var q Queue
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	firstCtx, firstCancel := context.WithCancel(ctx)
	defer firstCancel()
	release := make(chan struct{})
	f, err := q.Submit(firstCtx, "a", "1", func(ctx context.Context) (any, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-release:
			return "ok", nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	other, _ := q.Submit(ctx, "a", "1", nil)
	firstCancel()
	close(release)
	value, err := other.Wait(ctx)
	if err != nil || value != "ok" || f != other {
		t.Fatalf("shared job canceled: %v %v", value, err)
	}
}

func TestCanceledPendingJobDoesNotExecute(t *testing.T) {
	var q Queue
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	release := make(chan struct{})
	first, _ := q.Submit(ctx, "a", "1", func(context.Context) (any, error) {
		<-release
		return nil, nil
	})
	pendingCtx, cancelPending := context.WithCancel(ctx)
	defer cancelPending()
	var ran atomic.Bool
	pending, _ := q.Submit(pendingCtx, "a", "2", func(context.Context) (any, error) {
		ran.Store(true)
		return nil, nil
	})
	cancelPending()
	// Wait for the cancellation callback to stop the pending job.
	deadline := time.Now().Add(time.Second)
	for {
		q.mu.Lock()
		_, exists := q.lanes["a"].byID["2"]
		q.mu.Unlock()
		if !exists {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pending cancellation not applied")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if _, err := first.Wait(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pending.Wait(ctx); err == nil || ran.Load() {
		t.Fatal("canceled job executed")
	}
}
