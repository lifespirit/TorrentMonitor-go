package browserbroker

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestProfileRegistryPersistsWithoutStartingChromium(t *testing.T) {
	base := t.TempDir()
	cfg := Config{ProfileBase: base, Binary: "/invalid-browser", Platform: "wayland"}
	m := New(cfg, nil)
	if err := m.RegisterProfile("", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterProfile("socks5", "10.8.12.1:1400"); err != nil {
		t.Fatal(err)
	}
	ps := m.Profiles()
	if len(ps) != 2 {
		t.Fatalf("profiles = %+v", ps)
	}
	for _, p := range ps {
		if p.Running || p.Platform != "wayland" {
			t.Fatalf("unexpected profile state %+v", p)
		}
	}
	restarted := New(cfg, nil)
	got := restarted.Profiles()
	if len(got) != 2 || got[0] != ps[0] || got[1] != ps[1] {
		t.Fatalf("restored profiles = %+v, want %+v", got, ps)
	}
	if _, err := restarted.ManualTab(context.Background(), "unknown", ""); err == nil {
		t.Fatal("accepted unknown profile")
	}
}

func TestExplicitBrowserPlatform(t *testing.T) {
	for _, mode := range []string{"wayland", "x11", "headless"} {
		cfg := Config{Platform: mode, Headless: true}
		if got, err := cfg.launchPlatform(); err != nil || got != mode {
			t.Fatalf("platform %s: %s %v", mode, got, err)
		}
	}
	if _, err := (Config{Platform: "invalid"}).launchPlatform(); err == nil {
		t.Fatal("accepted unknown platform")
	}
}

// Exercise the normal launch path with a process and a loopback mock DevTools
// endpoint. No external site is contacted and no Chromium is needed.
func TestManualTabStartsStoppedProfileAndKeepsWorkTab(t *testing.T) {
	var mu sync.Mutex
	targets := map[string]bool{}
	next := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/json/version":
			_ = json.NewEncoder(w).Encode(map[string]string{"webSocketDebuggerUrl": "ws://" + r.Host + "/devtools/browser"})
		case r.URL.Path == "/json/list":
			mu.Lock()
			defer mu.Unlock()
			out := []map[string]string{}
			for id := range targets {
				out = append(out, map[string]string{"id": id, "type": "page", "url": "about:blank"})
			}
			_ = json.NewEncoder(w).Encode(out)
		case r.URL.Path == "/json/new" && r.Method == "PUT":
			mu.Lock()
			next++
			id := fmt.Sprintf("target-%d", next)
			targets[id] = true
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "webSocketDebuggerUrl": "ws://" + r.Host + "/devtools/" + id})
		case strings.HasPrefix(r.URL.Path, "/json/close/"):
			mu.Lock()
			delete(targets, strings.TrimPrefix(r.URL.Path, "/json/close/"))
			mu.Unlock()
			_, _ = w.Write([]byte("Target is closing"))
		case strings.HasPrefix(r.URL.Path, "/devtools/"):
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", websocketAccept(r.Header.Get("Sec-WebSocket-Key")))
			_ = rw.Flush()
			peer := &wsConn{conn: conn, r: bufio.NewReader(conn)}
			for {
				raw, e := peer.readMessage()
				if e != nil {
					return
				}
				var req struct {
					ID     int64
					Method string
				}
				if json.Unmarshal(raw, &req) != nil {
					return
				}
				result := map[string]any{}
				if req.Method == "Page.navigate" {
					result["loaderId"] = "loader"
				}
				resp, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
				if peer.writeText(resp) != nil {
					return
				}
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-chromium")
	script := "#!/bin/sh\nfor arg in \"$@\"; do case \"$arg\" in --user-data-dir=*) p=${arg#--user-data-dir=};; esac; done\nprintf '%s\\n' '" + u.Port() + "' > \"$p/DevToolsActivePort\"\nexec /bin/sleep 600\n"
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	m := New(Config{ProfileBase: filepath.Join(dir, "profiles"), Binary: bin, Platform: "headless"}, nil)
	defer func() {
		for _, p := range m.profiles {
			if p.cmd != nil && p.cmd.Process != nil {
				_ = p.cmd.Process.Kill()
				<-p.done
			}
		}
		m.Close()
	}()
	if err := m.RegisterProfile("", ""); err != nil {
		t.Fatal(err)
	}
	if m.Profiles()[0].Running {
		t.Fatal("registration started process")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	extra, err := m.ManualTab(ctx, "direct", "https://example.test/")
	if err != nil {
		t.Fatal(err)
	}
	if !extra.Manual || extra.Status != "needs_interaction" || !m.Profiles()[0].Running {
		t.Fatalf("manual start: %+v", extra)
	}
	p := m.profiles["direct"]
	pid := p.cmd.Process.Pid
	work, err := m.getTab(ctx, "tracker.test", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if work.snapshot().Manual || work.snapshot().Status != "idle" || pid != p.cmd.Process.Pid {
		t.Fatal("work tab didn't reuse existing browser")
	}
	again, err := m.ManualTab(ctx, "direct", "")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID == extra.ID || len(m.List()) != 3 {
		t.Fatal("manual tabs are not independent")
	}
	if _, err = m.Done(ctx, extra.ID); err == nil {
		t.Fatal("manual tab became scheduled tab")
	}
	if err = m.CloseManualTab(ctx, work.id); err == nil {
		t.Fatal("closed work tab through manual API")
	}
	if err = m.CloseManualTab(ctx, extra.ID); err != nil {
		t.Fatal(err)
	}
	if len(m.List()) != 2 || !m.Profiles()[0].Running || work.snapshot().Status != "idle" {
		t.Fatal("closing manual tab stopped work")
	}
}
