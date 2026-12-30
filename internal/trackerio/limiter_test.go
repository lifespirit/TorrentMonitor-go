package trackerio

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestCompletionGapAndIndependentTrackers(t *testing.T) {
	var limiter Limiter
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	gap := 40 * time.Millisecond
	first, err := limiter.Acquire(ctx, "a", gap)
	if err != nil {
		t.Fatal(err)
	}
	type acquired struct {
		at      time.Time
		release func(time.Duration)
		err     error
	}
	second := make(chan acquired, 1)
	go func() {
		release, err := limiter.Acquire(ctx, "a", gap)
		second <- acquired{time.Now(), release, err}
	}()
	other, err := limiter.Acquire(ctx, "b", gap)
	if err != nil {
		t.Fatal(err)
	}
	other(0)
	select {
	case got := <-second:
		if got.release != nil {
			got.release(0)
		}
		t.Fatal("same tracker acquired while first request active")
	case <-time.After(60 * time.Millisecond):
	}
	finished := time.Now()
	first(0)
	got := <-second
	if got.err != nil {
		t.Fatal(got.err)
	}
	got.release(0)
	if got.at.Sub(finished) < gap {
		t.Fatalf("gap %s, want at least %s after completion", got.at.Sub(finished), gap)
	}
}

func TestTransportPacesRedirectAndHonorsRetryAfter(t *testing.T) {
	var limiter Limiter
	var mu sync.Mutex
	starts := make(map[string]time.Time)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		starts[r.URL.Path] = time.Now()
		mu.Unlock()
		switch r.URL.Path {
		case "/start":
			http.Redirect(w, r, "/limited", http.StatusFound)
		case "/limited":
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			fmt.Fprint(w, "ok")
		}
	}))
	defer srv.Close()
	gap := 30 * time.Millisecond
	client := &http.Client{Transport: Transport{Scope: Scope{&limiter, "a", gap}, Timeout: 500 * time.Millisecond}}
	for _, path := range []string{"/start", "/next"} {
		res, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if starts["/limited"].Sub(starts["/start"]) < gap {
		t.Fatalf("redirect was not paced: %v", starts)
	}
	if starts["/next"].Sub(starts["/limited"]) < time.Second {
		t.Fatalf("Retry-After ignored: %v", starts)
	}
}
