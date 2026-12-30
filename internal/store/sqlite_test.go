//go:build cgo

package store

import (
	"context"
	"testing"

	"torrentmonitor-go/internal/core"
)

func TestSQLiteStorePersistsTorrents(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/tm.sqlite3"

	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	created, err := s.CreateTorrent(ctx, core.TorrentItem{
		Tracker:    "rutracker.org",
		Type:       core.TrackerTypeForum,
		Name:       "Persisted",
		TorrentID:  "777777",
		URL:        core.BuildTrackerURL("rutracker.org", "777777"),
		Path:       "/downloads",
		AutoUpdate: true,
	})
	if err != nil {
		t.Fatalf("CreateTorrent: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("reopen NewSQLiteStore: %v", err)
	}
	defer s2.Close()
	got, err := s2.GetTorrent(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetTorrent after reopen: %v", err)
	}
	if got.Name != "Persisted" || got.TorrentID != "777777" {
		t.Fatalf("unexpected persisted torrent: %+v", got)
	}

	b, err := s2.Bootstrap(ctx, true)
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if b.Version.Database != "sqlite" {
		t.Fatalf("database marker = %q", b.Version.Database)
	}
}

func TestSQLiteStoreListsCredentialAccessMode(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/tm.sqlite3"

	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	defer s.Close()

	creds, err := s.ListCredentials(ctx)
	if err != nil {
		t.Fatalf("ListCredentials: %v", err)
	}
	var rutID int64
	for _, c := range creds {
		if c.Tracker == "rutracker.org" {
			rutID = c.ID
			break
		}
	}
	if rutID == 0 {
		t.Fatalf("default rutracker credential not found")
	}
	mode := "chromium"
	if _, err := s.UpdateCredential(ctx, rutID, core.UpdateCredentialRequest{AccessMode: &mode}); err != nil {
		t.Fatalf("UpdateCredential: %v", err)
	}
	creds, err = s.ListCredentials(ctx)
	if err != nil {
		t.Fatalf("ListCredentials after update: %v", err)
	}
	for _, c := range creds {
		if c.ID == rutID {
			if c.AccessMode != core.AccessModeChromium {
				t.Fatalf("AccessMode = %q, want chromium; credential = %+v", c.AccessMode, c)
			}
			if c.Type != core.TrackerTypeForum {
				t.Fatalf("Type = %q, want forum; credential = %+v", c.Type, c)
			}
			return
		}
	}
	t.Fatalf("updated credential not found")
}

func TestSQLiteTrackerRequestDelayPersists(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/tm.sqlite3"
	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := s.ListCredentials(ctx)
	if err != nil || len(creds) == 0 {
		t.Fatalf("credentials: %v", err)
	}
	if creds[0].RequestDelaySeconds != 1 {
		t.Fatalf("default delay: %d", creds[0].RequestDelaySeconds)
	}
	id := creds[0].ID
	delay := 7
	if _, err := s.UpdateCredential(ctx, id, core.UpdateCredentialRequest{RequestDelaySeconds: &delay}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	creds, err = reopened.ListCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, cred := range creds {
		if cred.ID == id {
			if cred.RequestDelaySeconds != delay {
				t.Fatalf("delay=%d, want %d", cred.RequestDelaySeconds, delay)
			}
			return
		}
	}
	t.Fatal("credential not found")
}

func TestSQLiteMigratesTrackerRequestDelay(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/tm.sqlite3"
	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the credentials schema of the previous release.
	if err := s.execLocked("ALTER TABLE credentials DROP COLUMN request_delay_seconds"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	creds, err := reopened.ListCredentials(ctx)
	if err != nil || len(creds) == 0 {
		t.Fatalf("credentials after migration: %v", err)
	}
	for _, cred := range creds {
		if cred.RequestDelaySeconds != 1 {
			t.Fatalf("migrated default delay: %d", cred.RequestDelaySeconds)
		}
	}
}

func TestSQLiteRetiredAccessModeIsNotMigrated(t *testing.T) {
	ctx := context.Background()
	path := t.TempDir() + "/tm.sqlite3"
	s, err := NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	credentials, err := s.ListCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var id int64
	for _, c := range credentials {
		if c.Tracker == "rutracker.org" {
			id = c.ID
			break
		}
	}
	if id == 0 {
		t.Fatal("missing tracker")
	}
	legacy := "flaresolverr"
	if _, err = s.UpdateCredential(ctx, id, core.UpdateCredentialRequest{AccessMode: &legacy}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = NewSQLiteStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.EnsureCredentials(ctx, []core.Credential{{Tracker: "rutracker.org", AccessMode: core.AccessModeChromium}}); err != nil {
		t.Fatal(err)
	}
	credentials, err = s.ListCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range credentials {
		if c.ID == id {
			if string(c.AccessMode) != legacy {
				t.Fatalf("legacy mode changed: %q", c.AccessMode)
			}
			return
		}
	}
	t.Fatal("missing legacy credential")
}
