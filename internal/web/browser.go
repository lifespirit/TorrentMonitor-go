package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"torrentmonitor-go/internal/browserbroker"
	"torrentmonitor-go/ui"
)

// The live browser contains authenticated sessions. Never expose its viewer
// when the dashboard password is absent, even if the ordinary dashboard allows
// anonymous use.
func (s *Server) allowBrowser(w http.ResponseWriter, r *http.Request) bool {
	settings, err := s.core.GetSettings(r.Context())
	if err != nil || !authEnabled(settings) {
		writeError(w, http.StatusForbidden, "Для доступа к браузеру включите авторизацию и задайте пароль TorrentMonitor.")
		return false
	}
	if !s.isAuthenticated(r) {
		writeError(w, http.StatusUnauthorized, "Требуется вход в TorrentMonitor")
		return false
	}
	if s.cfg.Browser == nil {
		writeError(w, http.StatusServiceUnavailable, "Chromium backend is not configured")
		return false
	}
	return true
}
func (s *Server) browserPage(w http.ResponseWriter, r *http.Request) {
	if !s.allowBrowser(w, r) {
		return
	}
	if _, err := s.cfg.Browser.Get(r.PathValue("id")); err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := ui.FS.ReadFile("browser.html")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	_, _ = w.Write(b)
}
func (s *Server) browserList(w http.ResponseWriter, r *http.Request) {
	if !s.allowBrowser(w, r) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	if err := s.registerBrowserProfiles(r.Context()); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, map[string]any{"items": s.cfg.Browser.List(), "profiles": s.cfg.Browser.Profiles()}, nil)
}
func (s *Server) browserAction(w http.ResponseWriter, r *http.Request) {
	if !s.allowBrowser(w, r) {
		return
	}
	if r.Method == http.MethodPost && r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeError(w, http.StatusForbidden, "cross-site browser control is not allowed")
		return
	}
	id, action := r.PathValue("id"), r.PathValue("action")
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	b := s.cfg.Browser
	reply := func(v any, e error) {
		if e != nil {
			status := http.StatusConflict
			if errors.Is(e, browserbroker.ErrSessionNotFound) {
				status = http.StatusNotFound
			}
			writeError(w, status, e.Error())
			return
		}
		writeJSON(w, v, nil)
	}
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.Method == http.MethodGet && action == "":
		v, e := b.Get(id)
		reply(v, e)
	case r.Method == http.MethodGet && action == "frame":
		v, e := b.Frame(ctx, id)
		if e != nil {
			reply(nil, e)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(v)
	case r.Method == http.MethodPost && action == "pause":
		v, e := b.Pause(ctx, id)
		reply(v, e)
	case r.Method == http.MethodPost && action == "done":
		v, e := b.Done(ctx, id)
		reply(v, e)
	case r.Method == http.MethodPost && action == "input":
		var ev browserbroker.InputEvent
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&ev); e != nil {
			writeError(w, 400, "invalid browser input")
			return
		}
		e := b.Input(ctx, id, ev)
		reply(map[string]bool{"ok": e == nil}, e)
	case r.Method == http.MethodPost && action == "close":
		e := b.CloseManualTab(ctx, id)
		reply(map[string]bool{"ok": e == nil}, e)
	case r.Method == http.MethodPost && (action == "back" || action == "forward" || action == "reload"):
		e := b.NavigateHistory(ctx, id, action)
		reply(map[string]bool{"ok": e == nil}, e)
	case r.Method == http.MethodPost && action == "navigate":
		var req struct {
			URL string `json:"url"`
		}
		if e := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); e != nil {
			writeError(w, 400, "invalid browser URL")
			return
		}
		e := b.Navigate(ctx, id, req.URL)
		reply(map[string]bool{"ok": e == nil}, e)
	default:
		http.NotFound(w, r)
	}
}

// Current settings can describe a profile even before any torrent has been
// checked. Historical routes are separately restored by the manager.
func (s *Server) registerBrowserProfiles(ctx context.Context) error {
	if err := s.cfg.Browser.RegisterProfile("", ""); err != nil {
		return err
	}
	settings, err := s.core.GetSettings(ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(settings.ProxyAddress) != "" {
		kind := settings.ProxyType
		if strings.TrimSpace(kind) == "" {
			kind = "http"
		}
		if err = s.cfg.Browser.RegisterProfile(kind, settings.ProxyAddress); err != nil {
			// A bad proxy configuration must not hide direct and existing profiles.
			s.logger.Warn("cannot register configured Chromium proxy profile", "error", err)
		}
	}
	return nil
}
func (s *Server) browserManualTab(w http.ResponseWriter, r *http.Request) {
	if !s.allowBrowser(w, r) {
		return
	}
	if r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeError(w, http.StatusForbidden, "cross-site browser control is not allowed")
		return
	}
	var req struct {
		Profile string `json:"profile"`
		URL     string `json:"url"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeError(w, 400, "invalid manual tab request")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	if err := s.registerBrowserProfiles(ctx); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	info, err := s.cfg.Browser.ManualTab(ctx, req.Profile, req.URL)
	if err != nil {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, info, nil)
}
