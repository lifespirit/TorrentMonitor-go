// Package trackerio implements shared, completion-based tracker request pacing.
package trackerio

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const DefaultDelay = time.Second
const DefaultRetryAfter = 30 * time.Second

// Limiter's zero value is ready to use. Each tracker has an independent slot.
type Limiter struct {
	mu     sync.Mutex
	states map[string]*state
}

type state struct {
	slot     chan struct{}
	finished time.Time
	cooldown time.Time
}

func (l *Limiter) get(key string) *state {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.states == nil {
		l.states = make(map[string]*state)
	}
	s := l.states[key]
	if s == nil {
		s = &state{slot: make(chan struct{}, 1)}
		l.states[key] = s
	}
	return s
}

// Acquire holds the tracker slot until release is called. The delay is measured
// from completion of the previous response (not from its start).
func (l *Limiter) Acquire(ctx context.Context, key string, delay time.Duration) (func(time.Duration), error) {
	s := l.get(key)
	select {
	case s.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ready := s.finished.Add(delay)
	if s.cooldown.After(ready) {
		ready = s.cooldown
	}
	if wait := time.Until(ready); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			<-s.slot
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		<-s.slot
		return nil, err
	}
	var once sync.Once
	return func(cooldown time.Duration) {
		once.Do(func() {
			s.finished = time.Now()
			if until := s.finished.Add(cooldown); until.After(s.cooldown) {
				s.cooldown = until
			}
			<-s.slot
		})
	}, nil
}

type Scope struct {
	Limiter *Limiter
	Key     string
	Delay   time.Duration
}

type scopeKey struct{}

func WithScope(ctx context.Context, limiter *Limiter, key string, delay time.Duration) context.Context {
	return context.WithValue(ctx, scopeKey{}, Scope{Limiter: limiter, Key: key, Delay: delay})
}

// ScopeFrom shares the runner's limiter between Native and FlareSolverr.
// Standalone clients use their own fallback limiter.
func ScopeFrom(ctx context.Context, fallback *Limiter, key string, delay time.Duration) Scope {
	if scope, ok := ctx.Value(scopeKey{}).(Scope); ok {
		return scope
	}
	return Scope{Limiter: fallback, Key: key, Delay: delay}
}

func (s Scope) Acquire(ctx context.Context) (func(time.Duration), error) {
	return s.Limiter.Acquire(ctx, s.Key, s.Delay)
}

type StatusError struct {
	URL    string
	Status int
	Retry  time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s returned HTTP %d", e.URL, e.Status)
}

func RetryAfter(status int, value string) time.Duration {
	if status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable {
		return 0
	}
	value = strings.TrimSpace(value)
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		// Avoid duration overflow with untrusted headers.
		if seconds > int64((1<<63-1)/time.Second) {
			return time.Duration(1<<63 - 1)
		}
		return time.Duration(seconds) * time.Second
	}
	if at, err := http.ParseTime(value); err == nil {
		if delay := time.Until(at); delay > 0 {
			return delay
		}
		return 0
	}
	if status == http.StatusTooManyRequests {
		return DefaultRetryAfter
	}
	return 0
}

// Transport also paces redirects, because each HTTP exchange acquires a slot.
// The HTTP timeout starts after the slot is available; queued time is governed
// by the caller's context instead.
type Transport struct {
	Base    http.RoundTripper
	Scope   Scope
	Timeout time.Duration
}

func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	release, err := t.Scope.Acquire(req.Context())
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	cancel := func() {}
	if t.Timeout > 0 {
		var ctx context.Context
		ctx, cancel = context.WithTimeout(req.Context(), t.Timeout)
		req = req.WithContext(ctx)
	}
	base := t.Base
	if base == nil {
		base = http.DefaultTransport
	}
	res, err := base.RoundTrip(req)
	if err != nil {
		cancel()
		release(0)
		return res, err
	}
	cooldown := RetryAfter(res.StatusCode, res.Header.Get("Retry-After"))
	res.Body = &pacedBody{ReadCloser: res.Body, finish: func() {
		cancel()
		release(cooldown)
	}}
	return res, nil
}

type pacedBody struct {
	io.ReadCloser
	finish func()
	once   sync.Once
}

func (b *pacedBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(b.finish)
	return err
}
