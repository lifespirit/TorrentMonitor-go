package core_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"torrentmonitor-go/internal/core"
	"torrentmonitor-go/internal/sitetpl"
	"torrentmonitor-go/internal/store"
)

func TestMonitorManualAndAddedTorrentShareTrackerQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	startedA := make(chan string, 10)
	startedB := make(chan struct{}, 10)
	releaseA := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(releaseA) }) }
	var mu sync.Mutex
	var requests []string
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.URL.Path
		mu.Lock()
		requests = append(requests, name)
		mu.Unlock()
		startedA <- name
		if name == "/topic/1" {
			select {
			case <-releaseA:
			case <-r.Context().Done():
			}
		}
		fmt.Fprint(w, "ok")
	}))
	defer a.Close()
	defer unblock()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedB <- struct{}{}
		fmt.Fprint(w, "ok")
	}))
	defer b.Close()
	reg := &sitetpl.Registry{}
	reg.Register(sitetpl.Template{Site: "a.test", Domains: []string{"alias-a.test"},
		Item: sitetpl.ItemFlow{Page: sitetpl.HTTPRequest{URL: a.URL + "/topic/{{ item.torrent_id }}"}},
		Auth: sitetpl.Auth{Check: &sitetpl.HTTPRequest{URL: a.URL + "/login-check", Success: sitetpl.MatchRules{Contains: "ok"}}},
	})
	reg.Register(sitetpl.Template{Site: "b.test", Item: sitetpl.ItemFlow{Page: sitetpl.HTTPRequest{URL: b.URL + "/topic"}}})
	repo := store.NewMemoryStore()
	old, _ := repo.ListTorrents(ctx, "name", "asc", "")
	for _, item := range old {
		if err := repo.DeleteTorrent(ctx, item.ID); err != nil {
			t.Fatal(err)
		}
	}
	create := func(tracker, id, name string) core.TorrentItem {
		item, err := repo.CreateTorrent(ctx, core.TorrentItem{Tracker: tracker, TorrentID: id, Name: name, Type: core.TrackerTypeForum})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	create("a.test", "1", "First")
	second := create("alias-a.test", "2", "Second")
	create("b.test", "1", "Other")
	svc := core.NewServiceWithRunner(repo, nil, sitetpl.NewRunner(sitetpl.WithRegistry(reg)))
	creds, err := svc.ListCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var credID int64
	for _, cred := range creds {
		if cred.Tracker == "a.test" {
			credID = cred.ID
		}
	}
	if credID == 0 {
		t.Fatal("no canonical credential")
	}
	monitor := make(chan error, 1)
	go func() { monitor <- svc.RunMonitorOnce(ctx) }()
	select {
	case path := <-startedA:
		if path != "/topic/1" {
			t.Fatalf("unexpected first topic: %s", path)
		}
	case <-ctx.Done():
		t.Fatal("first tracker did not start")
	}
	select {
	case <-startedB:
	case <-time.After(time.Second):
		t.Fatal("other tracker blocked by slow tracker")
	}
	// The initial check uses the same queue as the running monitor.
	if err := svc.QueueTorrentCheck(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	manual := make(chan error, 1)
	login := make(chan error, 1)
	go func() { _, err := svc.CheckTorrent(ctx, second.ID); manual <- err }()
	go func() {
		_, err := svc.CheckCredentialLogin(ctx, credID, core.CredentialLoginCheckRequest{})
		login <- err
	}()
	select {
	case path := <-startedA:
		t.Fatalf("request overlapped with first topic: %s", path)
	case <-time.After(100 * time.Millisecond):
	}
	unblock()
	for _, done := range []chan error{manual, monitor, login} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("queued checks did not finish")
		}
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/topic/1", "/topic/2", "/login-check"}
	if len(requests) != len(want) {
		t.Fatalf("duplicate/missing tracker requests: %v", requests)
	}
	for i := range want {
		if requests[i] != want[i] {
			t.Fatalf("unexpected FIFO: %v", requests)
		}
	}
}
