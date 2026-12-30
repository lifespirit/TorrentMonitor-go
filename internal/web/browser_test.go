package web

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"torrentmonitor-go/internal/browserbroker"
	"torrentmonitor-go/internal/core"
	"torrentmonitor-go/internal/store"
)

func TestBrowserProfilesAndEmbeddedBootstrap(t *testing.T) {
	repo := store.NewMemoryStore()
	enable := true
	password := "profile-test-password"
	proxyType := "SOCKS5"
	proxy := "10.8.12.1:1400"
	if _, err := repo.UpdateSettings(context.Background(), core.UpdateSettingsRequest{Auth: &enable, AdminPassword: &password, ProxyType: &proxyType, ProxyAddress: &proxy}); err != nil {
		t.Fatal(err)
	}
	manager := browserbroker.New(browserbroker.Config{ProfileBase: t.TempDir(), Binary: "/nonexistent", Platform: "wayland"}, nil)
	defer manager.Close()
	coreService := core.NewServiceWithBrowser(repo, slog.Default(), nil, manager)
	s := NewServer(Config{Browser: manager}, coreService, nil, slog.Default())
	req := func(method, path, body string, cookie *http.Cookie, site string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if cookie != nil {
			r.AddCookie(cookie)
		}
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/", "/assets/bootstrap.min.css", "/assets/bootstrap.bundle.min.js", "/assets/bootstrap.LICENSE.txt"} {
		w := req("GET", path, "", nil, "")
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatalf("GET %s: %d", path, w.Code)
		}
		if path == "/" && !strings.Contains(w.Body.String(), "/assets/bootstrap.min.css") {
			t.Fatal("Bootstrap not included in index")
		}
	}
	if w := req("GET", "/api/v1/browser/sessions", "", nil, ""); w.Code != 401 {
		t.Fatalf("unauthorized list status %d", w.Code)
	}
	login := req("POST", "/api/v1/auth/login", `{"password":"profile-test-password"}`, nil, "")
	cookies := login.Result().Cookies()
	if login.Code != 200 || len(cookies) == 0 {
		t.Fatalf("login: %d %s", login.Code, login.Body)
	}
	list := req("GET", "/api/v1/browser/sessions", "", cookies[0], "")
	if list.Code != 200 {
		t.Fatalf("list: %d %s", list.Code, list.Body)
	}
	var rs struct {
		Profiles []browserbroker.ProfileInfo
		Items    []browserbroker.SessionInfo
	}
	if err := json.Unmarshal(list.Body.Bytes(), &rs); err != nil {
		t.Fatal(err)
	}
	if len(rs.Profiles) != 2 || len(rs.Items) != 0 {
		t.Fatalf("unexpected list: %+v", rs)
	}
	for _, p := range rs.Profiles {
		if p.Running || p.Platform != "wayland" {
			t.Fatalf("unexpected profile state %+v", p)
		}
	}
	if w := req("POST", "/api/v1/browser/manual-tabs", `{"profile":"direct"}`, cookies[0], "cross-site"); w.Code != 403 {
		t.Fatalf("cross-site control status %d", w.Code)
	}
	if w := req("POST", "/api/v1/browser/manual-tabs", `{"profile":"unknown"}`, cookies[0], "same-origin"); w.Code != 409 {
		t.Fatalf("unknown profile status %d", w.Code)
	}
}
