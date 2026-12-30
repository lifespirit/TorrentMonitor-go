package browserbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// ProfileInfo describes a configured or persisted profile, whether running or not.
type ProfileInfo struct {
	Key      string `json:"key"`
	Label    string `json:"label"`
	Running  bool   `json:"running"`
	Platform string `json:"platform"`
}

const routeMetadata = "torrentmonitor-profile.json"

func (cfg Config) launchPlatform() (string, error) {
	switch strings.ToLower(strings.TrimSpace(cfg.Platform)) {
	case "headless":
		return "headless", nil
	case "wayland", "x11":
		return strings.ToLower(strings.TrimSpace(cfg.Platform)), nil
	case "", "auto":
		if cfg.Headless {
			return "headless", nil
		}
		if os.Getenv("WAYLAND_DISPLAY") != "" {
			return "wayland", nil
		}
		if os.Getenv("DISPLAY") != "" {
			return "x11", nil
		}
		// Keep the legacy explicit graphical setting and let Chromium diagnose
		// an absent display, rather than silently switching to headless.
		return "auto", nil
	default:
		return "", errors.New("TM_BROWSER_PLATFORM must be auto, headless, wayland or x11")
	}
}

func (m *Manager) newProfile(rt route) *profile {
	return &profile{route: rt, path: filepath.Join(m.cfg.ProfileBase, rt.Key), cfg: m.cfg, logger: m.logger, tabs: map[string]*tab{}, manualTabs: map[string]*tab{}}
}
func (p *profile) persistRoute() error {
	if err := os.MkdirAll(p.path, 0700); err != nil {
		return err
	}
	if err := os.Chmod(p.path, 0700); err != nil {
		return err
	}
	data, err := json.Marshal(struct {
		Proxy string `json:"proxy"`
	}{p.route.Proxy})
	if err != nil {
		return err
	}
	// Atomic replace; the metadata is independent of Chromium's own files.
	f, err := os.CreateTemp(p.path, ".tm-profile-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(p.path, routeMetadata))
}
func (m *Manager) loadProfiles() {
	if m.cfg.ProfileBase == "" {
		return
	}
	dirs, err := os.ReadDir(m.cfg.ProfileBase)
	if err != nil {
		if !os.IsNotExist(err) {
			m.logger.Warn("read Chromium profile registry", "error", err)
		}
		return
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		path := filepath.Join(m.cfg.ProfileBase, d.Name(), routeMetadata)
		data, e := os.ReadFile(path)
		if e != nil {
			continue
		}
		var meta struct {
			Proxy string `json:"proxy"`
		}
		if e = json.Unmarshal(data, &meta); e != nil {
			m.logger.Warn("invalid Chromium profile metadata", "profile", d.Name())
			continue
		}
		kind := ""
		if meta.Proxy != "" {
			u, err := url.Parse(meta.Proxy)
			if err != nil {
				continue
			}
			kind = u.Scheme
		}
		rt, e := networkRoute(kind, meta.Proxy)
		if e != nil || rt.Key != d.Name() {
			m.logger.Warn("Chromium profile metadata does not match route", "profile", d.Name())
			continue
		}
		m.profiles[rt.Key] = m.newProfile(rt)
	}
}

// RegisterProfile does not start Chromium. It records the effective route so
// that the UI can select it even after a restart or a proxy configuration change.
func (m *Manager) isClosed() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.closed }

func (m *Manager) RegisterProfile(kind, address string) error {
	_, err := m.profileFor(kind, address)
	return err
}
func (p *profile) running() bool {
	if p.done == nil || p.endpoint == "" {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}
func (m *Manager) Profiles() []ProfileInfo {
	m.mu.Lock()
	ps := make([]*profile, 0, len(m.profiles))
	for _, p := range m.profiles {
		ps = append(ps, p)
	}
	m.mu.Unlock()
	out := make([]ProfileInfo, 0, len(ps))
	for _, p := range ps {
		p.mu.Lock()
		platform, _ := p.cfg.launchPlatform()
		out = append(out, ProfileInfo{Key: p.route.Key, Label: p.route.Label, Running: p.running(), Platform: platform})
		p.mu.Unlock()
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
func (m *Manager) ManualTab(ctx context.Context, key, raw string) (SessionInfo, error) {
	raw = strings.TrimSpace(raw)
	if raw != "" {
		if _, err := validPageURL(raw); err != nil {
			return SessionInfo{}, err
		}
	}
	m.mu.Lock()
	p := m.profiles[key]
	closed := m.closed
	m.mu.Unlock()
	if closed {
		return SessionInfo{}, errors.New("browser manager is closed")
	}
	if p == nil {
		return SessionInfo{}, errors.New("unknown browser profile")
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if m.isClosed() {
		return SessionInfo{}, errors.New("browser manager is closed")
	}
	if err := p.start(ctx); err != nil {
		return SessionInfo{}, err
	}
	if p.manualTabs == nil {
		p.manualTabs = map[string]*tab{}
	}
	for id, t := range p.manualTabs {
		select {
		case <-t.cdp.closed:
			delete(p.manualTabs, id)
		default:
		}
	}
	if len(p.manualTabs) >= 32 {
		return SessionInfo{}, errors.New("manual tab limit reached (32 per profile)")
	}
	t, err := p.newTab(ctx, "Ручная вкладка", true)
	if err != nil {
		return SessionInfo{}, err
	}
	if raw != "" {
		if _, err = t.navigate(ctx, raw); err != nil {
			_ = devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(t.target), nil)
			_ = t.cdp.Close()
			return SessionInfo{}, err
		}
		t.setPage(raw, "")
	}
	p.manualTabs[t.id] = t
	return t.snapshot(), nil
}
func (m *Manager) CloseManualTab(ctx context.Context, id string) error {
	t, err := m.find(id)
	if err != nil {
		return err
	}
	if !t.snapshot().Manual {
		return errors.New("only extra manual tabs can be closed")
	}
	p := t.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.manualTabs[id] != t {
		return ErrSessionNotFound
	}
	t.op.Lock()
	defer t.op.Unlock()
	if err = devtools(ctx, p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(t.target), nil); err != nil {
		var targets []struct{ ID string }
		if e := devtools(ctx, p.endpoint, http.MethodGet, "/json/list", &targets); e != nil {
			return err
		}
		for _, v := range targets {
			if v.ID == t.target {
				return fmt.Errorf("close browser tab: %w", err)
			}
		}
	}
	delete(p.manualTabs, id)
	t.setState("closed")
	_ = t.cdp.Close()
	return nil
}

// NavigateHistory is viewer-only. It never schedules a tracker job or clicks
// anything in the page; it implements ordinary browser navigation controls.
func (m *Manager) NavigateHistory(ctx context.Context, id, action string) error {
	t, err := m.find(id)
	if err != nil {
		return err
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status != "needs_interaction" {
		return errors.New("tracker is not paused for manual input")
	}
	switch action {
	case "reload":
		_, err = t.cdp.Call(ctx, "Page.reload", nil)
		return err
	case "back", "forward":
		raw, e := t.cdp.Call(ctx, "Page.getNavigationHistory", nil)
		if e != nil {
			return e
		}
		var history struct {
			CurrentIndex int `json:"currentIndex"`
			Entries      []struct {
				ID  int    `json:"id"`
				URL string `json:"url"`
			}
		}
		if e = json.Unmarshal(raw, &history); e != nil {
			return e
		}
		i := history.CurrentIndex - 1
		if action == "forward" {
			i = history.CurrentIndex + 1
		}
		if i < 0 || i >= len(history.Entries) {
			return errors.New("no browser history in that direction")
		}
		entry := history.Entries[i]
		if entry.URL != "about:blank" {
			if _, e = validPageURL(entry.URL); e != nil {
				return e
			}
		}
		_, e = t.cdp.Call(ctx, "Page.navigateToHistoryEntry", map[string]any{"entryId": entry.ID})
		if e == nil {
			t.setPage(entry.URL, "")
		}
		return e
	default:
		return errors.New("unknown browser navigation action")
	}
}
