// Package trackerqueue dispatches complete tracker operations in FIFO order.
package trackerqueue

import (
	"context"
	"fmt"
	"sync"
)

// Queue has one worker per active tracker. The zero value is ready to use.
type Queue struct {
	mu    sync.Mutex
	lanes map[string]*lane
}

type lane struct {
	pending []*job
	byID    map[string]*job
}

type Future struct {
	done  chan struct{}
	value any
	err   error
}

func (f *Future) Wait(ctx context.Context) (any, error) {
	select {
	case <-f.done:
		return f.value, f.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type job struct {
	future   *Future
	id       string
	ctx      context.Context
	cancel   context.CancelFunc
	run      func(context.Context) (any, error)
	waiters  int
	stops    []func() bool
	finished bool
}

// Submit attaches a caller to a pending/running job with the same nonempty ID,
// or enqueues a new job. A canceled caller never cancels work for other callers.
// The worker stops the operation when its last interested caller cancels.
func (q *Queue) Submit(ctx context.Context, tracker, id string, run func(context.Context) (any, error)) (*Future, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.lanes == nil {
		q.lanes = make(map[string]*lane)
	}
	l := q.lanes[tracker]
	if l == nil {
		l = &lane{byID: make(map[string]*job)}
		q.lanes[tracker] = l
		go q.work(tracker, l)
	}
	j := l.byID[id]
	if id == "" || j == nil || j.ctx.Err() != nil {
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		j = &job{future: &Future{done: make(chan struct{})}, id: id, ctx: workCtx, cancel: cancel, run: run}
		l.pending = append(l.pending, j)
		if id != "" {
			l.byID[id] = j
		}
	}
	j.waiters++
	// Background contexts need no cancellation callback.
	if ctx.Done() != nil {
		stop := context.AfterFunc(ctx, func() {
			q.mu.Lock()
			defer q.mu.Unlock()
			if !j.finished {
				j.waiters--
				if j.waiters == 0 {
					j.cancel()
					if l.byID[j.id] == j {
						delete(l.byID, j.id)
					}
				}
			}
		})
		j.stops = append(j.stops, stop)
	}
	return j.future, nil
}

func (q *Queue) work(tracker string, l *lane) {
	for {
		q.mu.Lock()
		if len(l.pending) == 0 {
			delete(q.lanes, tracker)
			q.mu.Unlock()
			return
		}
		j := l.pending[0]
		l.pending[0] = nil
		l.pending = l.pending[1:]
		q.mu.Unlock()

		value, err := execute(j)
		q.mu.Lock()
		j.finished = true
		j.cancel()
		for _, stop := range j.stops {
			stop()
		}
		if l.byID[j.id] == j {
			delete(l.byID, j.id)
		}
		j.future.value, j.future.err = value, err
		close(j.future.done)
		q.mu.Unlock()
	}
}

func execute(j *job) (value any, err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("tracker operation panicked: %v", p)
		}
	}()
	if err := j.ctx.Err(); err != nil {
		return nil, err
	}
	return j.run(j.ctx)
}
