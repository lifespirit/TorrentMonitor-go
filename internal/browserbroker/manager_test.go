package browserbroker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func TestPersistentProfileRouteIsolation(t *testing.T) {
	m := New(Config{ProfileBase: t.TempDir()}, nil)
	a, err := m.profileFor("socks5", "10.8.12.1:1400")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.profileFor("socks", "socks5://10.8.12.1:1400")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("same effective route must reuse profile")
	}
	direct, err := m.profileFor("", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := m.profileFor("socks5", "10.8.12.1:1401")
	if err != nil {
		t.Fatal(err)
	}
	if direct.path == a.path || other.path == a.path {
		t.Fatal("conflicting profile paths")
	}
	restarted := New(m.cfg, nil)
	after, err := restarted.profileFor("socks5", "10.8.12.1:1400")
	if err != nil {
		t.Fatal(err)
	}
	if a.path != after.path || filepath.Dir(a.path) != m.cfg.ProfileBase {
		t.Fatal("profile is not stable")
	}
	for _, p := range []struct{ k, a string }{{"socks5", ""}, {"socks5", "http://host:123"}, {"socks5", "user:pass@host:123"}, {"socks5", "host"}, {"ftp", "host:123"}} {
		if _, err := m.profileFor(p.k, p.a); err == nil {
			t.Errorf("accepted invalid proxy: %q %q", p.k, p.a)
		}
	}
}

func TestManualPauseIsPerTracker(t *testing.T) {
	m := New(Config{ProfileBase: t.TempDir()}, nil)
	p, _ := m.profileFor("", "")
	a := &tab{id: "a", tracker: "a", p: p, cdp: &cdpConn{closed: make(chan struct{})}, info: SessionInfo{Status: "idle"}}
	b := &tab{id: "b", tracker: "b", p: p, cdp: &cdpConn{closed: make(chan struct{})}, info: SessionInfo{Status: "idle"}}
	p.tabs["a"] = a
	p.tabs["b"] = b
	if _, err := m.Pause(context.Background(), "a"); err != nil {
		t.Fatal(err)
	}
	if a.snapshot().Status != "needs_interaction" || b.snapshot().Status != "idle" {
		t.Fatal("pause leaked to other tracker")
	}
	var interaction *NeedsInteractionError
	if !errors.As(a.interaction("manual"), &interaction) || interaction.SessionID != "a" {
		t.Fatal("no viewer reference")
	}
	b.op.Lock()
	defer b.op.Unlock()
	if _, err := m.Pause(context.Background(), "b"); err == nil {
		t.Fatal("pause raced running request")
	}
}

func TestCheckboxClassification(t *testing.T) {
	for _, bad := range []string{"http://challenges.cloudflare.com/x", "https://challenges.cloudflare.com.example/x", "https://challenges.cloudflare.com@other.test/"} {
		if trustedWidget(bad) {
			t.Errorf("accepted untrusted widget %s", bad)
		}
	}
	if !trustedWidget("https://challenges.cloudflare.com/cdn-cgi/challenge-platform/") {
		t.Fatal("known widget rejected")
	}
	a := domNode{NodeName: "INPUT", BackendNodeID: 1, Attributes: []string{"type", "checkbox"}}
	b := domNode{NodeName: "INPUT", BackendNodeID: 2, Attributes: []string{"type", "checkbox", "disabled", ""}}
	d := domNode{Children: []domNode{a, b}}
	if v, ok := simpleCheckbox(d); !ok || v.BackendNodeID != 1 {
		t.Fatal("simple checkbox not recognized")
	}
	d.Children[1].Attributes = []string{"type", "checkbox"}
	if _, ok := simpleCheckbox(d); ok {
		t.Fatal("ambiguous checkbox accepted")
	}
	if _, _, ok := checkboxCenter([]float64{0, 0, 24, 0, 24, 24, 0, 24}); !ok {
		t.Fatal("valid box rejected")
	}
	if _, _, ok := checkboxCenter([]float64{0, 0, 300, 0, 300, 24, 0, 24}); ok {
		t.Fatal("oversized box accepted")
	}
}
