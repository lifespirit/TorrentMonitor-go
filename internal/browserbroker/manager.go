// Package browserbroker owns managed Chromium profiles and their per-tracker tabs.
package browserbroker

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"torrentmonitor-go/internal/trackerio"
)

var ErrSessionNotFound = errors.New("browser session not found")

type NeedsInteractionError struct {
	Tracker   string
	SessionID string
	ViewerURL string
	Message   string
}

func (e *NeedsInteractionError) Error() string { return e.Message }

type Config struct {
	Binary      string
	ProfileBase string
	Headless    bool   // compatibility with TM_BROWSER_HEADLESS
	Platform    string // auto, headless, wayland, x11
}

type Manager struct {
	cfg      Config
	logger   *slog.Logger
	mu       sync.Mutex
	closed   bool
	profiles map[string]*profile
	limits   trackerio.Limiter
}
type profile struct {
	route      route
	path       string
	cfg        Config
	logger     *slog.Logger
	mu         sync.Mutex
	endpoint   string
	cmd        *exec.Cmd
	done       chan struct{}
	tabs       map[string]*tab
	manualTabs map[string]*tab
}
type route struct{ Key, Label, Proxy string }
type SessionInfo struct {
	ID           string `json:"id"`
	Tracker      string `json:"tracker"`
	Profile      string `json:"profile"`
	ProfileLabel string `json:"profile_label"`
	URL          string `json:"url"`
	Title        string `json:"title"`
	Status       string `json:"status"`
	ViewerURL    string `json:"viewer_url"`
	Manual       bool   `json:"manual"`
}
type tab struct {
	id, tracker string
	p           *profile
	target      string
	cdp         *cdpConn
	op          sync.Mutex
	mu          sync.RWMutex
	info        SessionInfo
	docMu       sync.Mutex
	documents   map[string]documentResponse
}
type documentResponse struct {
	URL        string
	Status     int
	RetryAfter string
}

func New(cfg Config, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Binary == "" {
		cfg.Binary = strings.TrimSpace(os.Getenv("TM_BROWSER_BINARY"))
	}
	if cfg.ProfileBase == "" {
		cfg.ProfileBase = strings.TrimSpace(os.Getenv("TM_BROWSER_PROFILE_BASE"))
	}
	if cfg.ProfileBase == "" {
		base := os.Getenv("XDG_DATA_HOME")
		if base == "" {
			if home, err := os.UserHomeDir(); err == nil && home != "" {
				base = filepath.Join(home, ".local", "share")
			}
		}
		if base != "" {
			cfg.ProfileBase = filepath.Join(base, "torrentmonitor-go", "browser")
		}
	}
	m := &Manager{cfg: cfg, logger: logger, profiles: map[string]*profile{}}
	m.loadProfiles()
	return m
}

// ConfigFromEnv selects ordinary display-mode Chromium on a graphical host,
// and headless Chromium on a server unless explicitly overridden.
func ConfigFromEnv() Config {
	headless := os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
	switch strings.ToLower(strings.TrimSpace(os.Getenv("TM_BROWSER_HEADLESS"))) {
	case "true", "1", "yes":
		headless = true
	case "false", "0", "no":
		headless = false
	}
	platform := strings.ToLower(strings.TrimSpace(os.Getenv("TM_BROWSER_PLATFORM")))
	if platform == "auto" {
		headless = os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
	}
	return Config{Headless: headless, Platform: platform}
}

func networkRoute(kind, address string) (route, error) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	address = strings.TrimSpace(address)
	if address == "" {
		if kind != "" {
			return route{}, errors.New("proxy address is required")
		}
		return route{Key: "direct", Label: "Без прокси"}, nil
	}
	if kind == "socks" {
		kind = "socks5"
	}
	if kind == "" {
		kind = "http"
	}
	if !strings.Contains(address, "://") {
		address = kind + "://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return route{}, errors.New("invalid or authenticated Chromium proxy")
	}
	if u.Scheme == "socks" {
		u.Scheme = "socks5"
	}
	if u.Scheme != "socks5" && u.Scheme != "http" && u.Scheme != "https" {
		return route{}, errors.New("unsupported Chromium proxy type")
	}
	if u.Scheme != kind {
		return route{}, errors.New("proxy URL scheme conflicts with configured type")
	}
	port := u.Port()
	if port == "" {
		if kind == "socks5" {
			return route{}, errors.New("SOCKS5 port is required")
		}
		port = "80"
		if kind == "https" {
			port = "443"
		}
	}
	u.Host = net.JoinHostPort(strings.ToLower(u.Hostname()), port)
	canonical := u.String()
	hash := sha256.Sum256([]byte(canonical))
	return route{Key: "proxy-" + hex.EncodeToString(hash[:12]), Label: canonical, Proxy: canonical}, nil
}

func (m *Manager) profileFor(kind, address string) (*profile, error) {
	rt, err := networkRoute(kind, address)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("browser manager is closed")
	}
	if p := m.profiles[rt.Key]; p != nil {
		return p, nil
	}
	if m.cfg.ProfileBase == "" {
		return nil, errors.New("persistent Chromium profile directory is not configured")
	}
	p := m.newProfile(rt)
	if err := p.persistRoute(); err != nil {
		return nil, err
	}
	m.profiles[rt.Key] = p
	return p, nil
}
func (m *Manager) getTab(ctx context.Context, tracker, kind, address string) (*tab, error) {
	tracker = strings.ToLower(strings.TrimSpace(tracker))
	if tracker == "" {
		return nil, errors.New("tracker is required")
	}
	p, err := m.profileFor(kind, address)
	if err != nil {
		return nil, err
	}
	if err = m.retireOtherTabs(ctx, tracker, p); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.isClosed() {
		return nil, errors.New("browser manager is closed")
	}
	if err = p.start(ctx); err != nil {
		return nil, err
	}
	if t := p.tabs[tracker]; t != nil {
		select {
		case <-t.cdp.closed:
			if err := devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(t.target), nil); err != nil {
				// A disconnected tab may already have been closed by Chromium.
				var targets []struct{ ID string }
				if e := devtools(ctx, p.endpoint, http.MethodGet, "/json/list", &targets); e != nil {
					return nil, e
				}
				for _, target := range targets {
					if target.ID == t.target {
						return nil, err
					}
				}
			}
			delete(p.tabs, tracker)
		default:
			return t, nil
		}
	}
	t, err := p.newTab(ctx, tracker, false)
	if err != nil {
		return nil, err
	}
	p.tabs[tracker] = t
	return t, nil
}

// newTab is called with p.mu held, and never starts another Chromium.
func (p *profile) newTab(ctx context.Context, tracker string, manual bool) (*tab, error) {
	var target struct {
		ID        string `json:"id"`
		WebSocket string `json:"webSocketDebuggerUrl"`
	}
	if err := devtools(ctx, p.endpoint, http.MethodPut, "/json/new?about:blank", &target); err != nil {
		return nil, err
	}
	if target.ID == "" || target.WebSocket == "" {
		return nil, errors.New("Chromium returned empty tab target")
	}
	cdp, err := newCDP(ctx, target.WebSocket)
	if err != nil {
		_ = devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(target.ID), nil)
		return nil, err
	}
	id := randomID()
	t := &tab{id: id, tracker: tracker, p: p, target: target.ID, cdp: cdp, documents: map[string]documentResponse{}}
	t.info = SessionInfo{ID: id, Tracker: tracker, Profile: p.route.Key, ProfileLabel: p.route.Label, Status: "idle", ViewerURL: "/browser/session/" + id, URL: "about:blank", Manual: manual}
	if manual {
		t.info.Status = "needs_interaction"
	}
	go t.events()
	for _, method := range []string{"Page.enable", "Network.enable", "Runtime.enable"} {
		if _, err = cdp.Call(ctx, method, nil); err != nil {
			_ = cdp.Close()
			_ = devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(target.ID), nil)
			return nil, err
		}
	}
	return t, nil
}

func randomID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func (p *profile) start(ctx context.Context) error {
	if p.done != nil {
		select {
		case <-p.done:
			for _, tabs := range []map[string]*tab{p.tabs, p.manualTabs} {
				for _, t := range tabs {
					_ = t.cdp.Close()
				}
			}
			p.tabs = map[string]*tab{}
			p.manualTabs = map[string]*tab{}
			p.done = nil
			p.endpoint = ""
		default:
			if p.endpoint == "" {
				return errors.New("Chromium startup has not completed")
			}
			return nil
		}
	}
	if err := os.MkdirAll(p.path, 0700); err != nil {
		return err
	}
	if err := os.Chmod(p.path, 0700); err != nil {
		return err
	}
	binary := p.cfg.Binary
	if binary == "" {
		for _, name := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
			if b, err := exec.LookPath(name); err == nil {
				binary = b
				break
			}
		}
	}
	if binary == "" {
		return errors.New("Chromium binary not found; install chromium or set TM_BROWSER_BINARY")
	}
	args := []string{"--remote-debugging-address=127.0.0.1", "--remote-debugging-port=0", "--user-data-dir=" + p.path, "--no-first-run", "--no-default-browser-check", "--window-size=1280,900", "--force-device-scale-factor=1"}
	platform, err := p.cfg.launchPlatform()
	if err != nil {
		return err
	}
	switch platform {
	case "headless":
		args = append(args, "--headless=new")
	case "wayland", "x11":
		args = append(args, "--ozone-platform="+platform)
	}
	if p.route.Proxy == "" {
		args = append(args, "--no-proxy-server")
	} else {
		args = append(args, "--proxy-server="+p.route.Proxy)
	}
	args = append(args, "about:blank")
	// This file is generated by Chromium in the dedicated profile on startup.
	active := filepath.Join(p.path, "DevToolsActivePort")
	if err := os.Remove(active); err != nil && !os.IsNotExist(err) {
		return err
	}
	p.logger.Info("starting Chromium", "profile", p.route.Key, "platform", platform, "binary", binary, "cdp", "loopback")
	cmd := exec.Command(binary, args...)
	// Do not disable Chromium's sandbox or expose the DevTools listener.
	cmd.Stdout = io.Discard
	// Preserve startup diagnostics without logging URLs, cookies or command payloads.
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return err
	}
	p.cmd = cmd
	p.done = make(chan struct{})
	done := p.done
	go func() {
		err := cmd.Wait()
		close(done)
		if err != nil {
			p.logger.Warn("Chromium process exited", "profile", p.route.Key, "error", err)
		}
	}()
	startup, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return errors.New("Chromium exited before DevTools became ready (check the sandbox/display and profile lock)")
		case <-startup.Done():
			_ = cmd.Process.Kill()
			return fmt.Errorf("start Chromium: %w", startup.Err())
		case <-ticker.C:
			b, err := os.ReadFile(active)
			if err != nil {
				continue
			}
			port, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				continue
			}
			endpoint := "http://127.0.0.1:" + port
			var version struct {
				Browser   string
				WebSocket string `json:"webSocketDebuggerUrl"`
			}
			if err = devtools(startup, endpoint, http.MethodGet, "/json/version", &version); err != nil || version.WebSocket == "" {
				continue
			}
			p.endpoint = endpoint
			// Restored pages are not work tabs; the dedicated profile retains cookies
			// and local storage but only one new, controlled tab is used per tracker.
			var targets []struct{ ID, Type, URL string }
			if devtools(startup, endpoint, http.MethodGet, "/json/list", &targets) == nil {
				for _, v := range targets {
					if v.Type == "page" && v.URL != "about:blank" {
						_ = devtools(startup, endpoint, http.MethodGet, "/json/close/"+url.PathEscape(v.ID), nil)
					}
				}
			}
			p.logger.Info("Chromium ready", "profile", p.route.Key, "platform", platform)
			return nil
		}
	}
}

var devtoolsClient = &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Proxy: nil}}

func devtools(ctx context.Context, base, method, path string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, method, base+path, nil)
	if err != nil {
		return err
	}
	res, err := devtoolsClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("DevTools HTTP %d", res.StatusCode)
	}
	if dst == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(dst)
}

func (m *Manager) allTabs() []*tab {
	m.mu.Lock()
	ps := make([]*profile, 0, len(m.profiles))
	for _, p := range m.profiles {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	var ts []*tab
	for _, p := range ps {
		p.mu.Lock()
		for _, tabs := range []map[string]*tab{p.tabs, p.manualTabs} {
			for _, t := range tabs {
				select {
				case <-t.cdp.closed:
				default:
					ts = append(ts, t)
				}
			}
		}
		p.mu.Unlock()
	}
	return ts
}
func (m *Manager) List() []SessionInfo {
	out := []SessionInfo{}
	for _, t := range m.allTabs() {
		out = append(out, t.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Profile == out[j].Profile {
			return out[i].Tracker < out[j].Tracker
		}
		return out[i].Profile < out[j].Profile
	})
	return out
}
func (m *Manager) find(id string) (*tab, error) {
	for _, t := range m.allTabs() {
		if t.id == id {
			return t, nil
		}
	}
	return nil, ErrSessionNotFound
}
func (t *tab) snapshot() SessionInfo  { t.mu.RLock(); defer t.mu.RUnlock(); return t.info }
func (t *tab) setState(status string) { t.mu.Lock(); t.info.Status = status; t.mu.Unlock() }
func (t *tab) setPage(raw, title string) {
	t.mu.Lock()
	t.info.URL = raw
	t.info.Title = title
	t.mu.Unlock()
}
func (t *tab) interaction(message string) error {
	t.setState("needs_interaction")
	return &NeedsInteractionError{Tracker: t.tracker, SessionID: t.id, ViewerURL: "/browser/session/" + t.id, Message: message}
}
func (m *Manager) Get(id string) (SessionInfo, error) {
	t, e := m.find(id)
	if e != nil {
		return SessionInfo{}, e
	}
	return t.snapshot(), nil
}

func (m *Manager) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	ps := make([]*profile, 0, len(m.profiles))
	for _, p := range m.profiles {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func(p *profile) {
			defer wg.Done()
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.done == nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
			defer cancel()
			var v struct {
				W string `json:"webSocketDebuggerUrl"`
			}
			if devtools(ctx, p.endpoint, http.MethodGet, "/json/version", &v) == nil && v.W != "" {
				if c, e := newCDP(ctx, v.W); e == nil {
					_, _ = c.Call(ctx, "Browser.close", nil)
					_ = c.Close()
				}
			}
			select {
			case <-p.done:
			case <-ctx.Done():
				if p.cmd != nil && p.cmd.Process != nil {
					_ = p.cmd.Process.Kill()
				}
			}
			for _, tabs := range []map[string]*tab{p.tabs, p.manualTabs} {
				for _, t := range tabs {
					_ = t.cdp.Close()
				}
			}
		}(p)
	}
	wg.Wait()
}

// The tracker queue serializes getTab calls for a tracker. When its effective
// proxy changes, retire the former work tab without deleting its profile.
func (m *Manager) retireOtherTabs(ctx context.Context, tracker string, keep *profile) error {
	m.mu.Lock()
	others := make([]*profile, 0, len(m.profiles))
	for _, p := range m.profiles {
		if p != keep {
			others = append(others, p)
		}
	}
	m.mu.Unlock()
	for _, p := range others {
		p.mu.Lock()
		t := p.tabs[tracker]
		if t == nil {
			p.mu.Unlock()
			continue
		}
		if !t.op.TryLock() {
			p.mu.Unlock()
			return errors.New("previous tracker tab is busy; retry after it finishes")
		}
		err := devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(t.target), nil)
		if err != nil {
			var targets []struct{ ID string }
			if e := devtools(ctx, p.endpoint, http.MethodGet, "/json/list", &targets); e == nil {
				err = nil
				for _, v := range targets {
					if v.ID == t.target {
						err = errors.New("previous tracker tab remains open")
						break
					}
				}
			} else if p.done != nil {
				select {
				case <-p.done:
					err = nil
				default:
				}
			}
		}
		if err == nil {
			_ = t.cdp.Close()
			delete(p.tabs, tracker)
		}
		t.op.Unlock()
		p.mu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}
