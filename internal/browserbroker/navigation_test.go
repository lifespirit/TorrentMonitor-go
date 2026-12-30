package browserbroker

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"
)

// A local CDP peer verifies the exact navigation command without contacting
// external websites or requiring an installed Chromium.
func TestManualNavigationAcrossOrigins(t *testing.T) {
	m := New(Config{ProfileBase: t.TempDir()}, nil)
	p, err := m.profileFor("socks5", "10.8.12.1:1400")
	if err != nil {
		t.Fatal(err)
	}
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	c := &cdpConn{ws: &wsConn{conn: client, r: bufio.NewReader(client)}, pending: map[int64]chan cdpResponse{}, events: make(chan cdpEvent, 64), closed: make(chan struct{})}
	go c.readLoop()
	tab := &tab{id: "view", tracker: "rutracker.org", p: p, cdp: c, info: SessionInfo{ID: "view", Tracker: "rutracker.org", Profile: p.route.Key, URL: "https://rutracker.org/forum/", Status: "needs_interaction"}}
	p.tabs[tab.tracker] = tab
	peer := &wsConn{conn: server, r: bufio.NewReader(server)}
	destinations := []string{"https://debug.challenges.cloudflare.com/", "https://rutracker.org/forum/"}
	sent := make(chan string, len(destinations))
	go func() {
		defer close(sent)
		for range destinations {
			payload, e := peer.readMessage()
			if e != nil {
				return
			}
			var req struct {
				ID     int64
				Method string
				Params struct{ URL string }
			}
			if json.Unmarshal(payload, &req) != nil || req.Method != "Page.navigate" {
				return
			}
			sent <- req.Params.URL
			response, _ := json.Marshal(map[string]any{"id": req.ID, "result": map[string]string{"loaderId": "loader"}})
			if peer.writeText(response) != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, url := range destinations {
		if err = m.Navigate(ctx, "view", url); err != nil {
			t.Fatal(err)
		}
		if got := <-sent; got != url {
			t.Fatalf("navigation %q, want %q", got, url)
		}
		info := tab.snapshot()
		if info.URL != url || info.Status != "needs_interaction" || info.Profile != p.route.Key || info.ID != "view" {
			t.Fatalf("manual navigation changed session: %+v", info)
		}
	}
	for _, raw := range []string{"file:///etc/passwd", "chrome://settings/", "javascript:alert(1)", "https://user:pass@example.org/"} {
		if err = m.Navigate(ctx, "view", raw); err == nil {
			t.Errorf("accepted invalid manual URL: %q", raw)
		}
	}
	tab.setState("idle")
	if err = m.Navigate(ctx, "view", destinations[0]); err == nil {
		t.Fatal("navigation accepted outside manual mode")
	}
	if sameOrigin(destinations[0], destinations[1]) {
		t.Fatal("automated origin check changed")
	}
}
