package core

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"torrentmonitor-go/internal/browserbroker"
	"torrentmonitor-go/internal/notify"
	"torrentmonitor-go/internal/sitetpl"
	"torrentmonitor-go/internal/torrentclient"
	"torrentmonitor-go/internal/trackerio"
	"torrentmonitor-go/internal/trackerqueue"
)

var (
	ErrNotFound      = errors.New("not found")
	ErrTorrentExists = errors.New("тема уже существует")
)

type Repository interface {
	ListTorrents(ctx context.Context, sortBy, dir, filter string) ([]TorrentItem, error)
	GetTorrent(ctx context.Context, id int64) (TorrentItem, error)
	CreateTorrent(ctx context.Context, item TorrentItem) (TorrentItem, error)
	UpdateTorrent(ctx context.Context, id int64, patch UpdateTorrentRequest) (TorrentItem, error)
	SetTorrentClientHash(ctx context.Context, id int64, hash string) (TorrentItem, error)
	DeleteTorrent(ctx context.Context, id int64) error

	ListWarnings(ctx context.Context) ([]Warning, error)
	CreateWarning(ctx context.Context, warning Warning) (Warning, error)
	ClearWarnings(ctx context.Context, tracker string) (int, error)
	ListNews(ctx context.Context) ([]News, error)
	MarkNewsRead(ctx context.Context, id int64) error
	ListCredentials(ctx context.Context) ([]Credential, error)
	EnsureCredentials(ctx context.Context, credentials []Credential) error
	UpdateCredential(ctx context.Context, id int64, patch UpdateCredentialRequest) (Credential, error)
	GetSettings(ctx context.Context) (Settings, error)
	UpdateSettings(ctx context.Context, patch UpdateSettingsRequest) (Settings, error)
	SaveTorrentClientSession(ctx context.Context, cookie string, expires *time.Time) error
	Bootstrap(ctx context.Context, authenticated bool) (Bootstrap, error)
}

type Service struct {
	repo     Repository
	logger   *slog.Logger
	runner   *sitetpl.Runner
	browser  *browserbroker.Manager
	addMu    sync.Mutex
	clientMu sync.Mutex
	checks   trackerqueue.Queue
}

func NewService(repo Repository, logger *slog.Logger) *Service {
	return &Service{repo: repo, logger: serviceLogger(logger), runner: sitetpl.NewRunner()}
}

func NewServiceWithRunner(repo Repository, logger *slog.Logger, runner *sitetpl.Runner) *Service {
	if runner == nil {
		runner = sitetpl.NewRunner()
	}
	return &Service{repo: repo, logger: serviceLogger(logger), runner: runner}
}

func NewServiceWithBrowser(repo Repository, logger *slog.Logger, runner *sitetpl.Runner, browser *browserbroker.Manager) *Service {
	if runner == nil {
		runner = sitetpl.NewRunner()
	}
	return &Service{repo: repo, logger: serviceLogger(logger), runner: runner, browser: browser}
}

func serviceLogger(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.Default()
	}
	return logger
}

func (s *Service) Bootstrap(ctx context.Context, authenticated bool) (Bootstrap, error) {
	b, err := s.repo.Bootstrap(ctx, authenticated)
	if err != nil {
		return b, err
	}
	settings, settingsErr := s.repo.GetSettings(ctx)
	if settingsErr == nil {
		passwordSet := strings.TrimSpace(settings.AuthPasswordHash) != ""
		b.Auth.Enabled = settings.Auth && passwordSet
		b.Auth.PasswordSet = passwordSet
		b.Auth.Authenticated = authenticated || !b.Auth.Enabled
	}
	return b, nil
}

func (s *Service) ListTorrents(ctx context.Context, sortBy, dir, filter string) ([]TorrentItem, error) {
	return s.repo.ListTorrents(ctx, sortBy, dir, filter)
}

func (s *Service) GetTorrent(ctx context.Context, id int64) (TorrentItem, error) {
	return s.repo.GetTorrent(ctx, id)
}

func (s *Service) AddTorrent(ctx context.Context, req AddTorrentRequest) (TorrentItem, error) {
	s.addMu.Lock()
	defer s.addMu.Unlock()

	if req.Kind == "" {
		req.Kind = TorrentKindTheme
	}

	item := TorrentItem{
		Name:        strings.TrimSpace(req.Name),
		Path:        strings.TrimSpace(req.Path),
		AutoUpdate:  req.UpdateHeader,
		UpdateTitle: req.UpdateHeader,
	}

	switch req.Kind {
	case TorrentKindTheme:
		tracker, tid, err := parseTrackerURL(req.URL)
		if err != nil {
			return TorrentItem{}, err
		}
		item.Tracker = s.trackerKey(tracker)
		item.Type = TrackerTypeForum
		item.TorrentID = tid
		item.URL = BuildTrackerURL(item.Tracker, tid)
		if item.Name == "" {
			item.Name = item.URL
		}
	case TorrentKindSeries:
		if strings.TrimSpace(req.Tracker) == "" || strings.TrimSpace(req.Name) == "" {
			return TorrentItem{}, errors.New("tracker and name are required")
		}
		item.Tracker = strings.TrimSpace(strings.ToLower(req.Tracker))
		item.Type = TrackerTypeRSS
		item.Name = strings.TrimSpace(req.Name)
		item.Quality = qualityFor(item.Tracker, req.HD)
	default:
		return TorrentItem{}, fmt.Errorf("unsupported torrent kind: %s", req.Kind)
	}
	if item.Type == TrackerTypeForum {
		items, err := s.repo.ListTorrents(ctx, "name", "asc", "")
		if err != nil {
			return TorrentItem{}, err
		}
		for _, existing := range items {
			if existing.Type == TrackerTypeForum && s.trackerKey(existing.Tracker) == item.Tracker && existing.TorrentID == item.TorrentID {
				return existing, ErrTorrentExists
			}
		}
	}

	created, err := s.repo.CreateTorrent(ctx, item)
	if err == nil {
		s.logger.Info("torrent added", "id", created.ID, "tracker", created.Tracker, "name", created.Name)
	}
	return created, err
}

func (s *Service) UpdateTorrent(ctx context.Context, id int64, patch UpdateTorrentRequest) (TorrentItem, error) {
	return s.repo.UpdateTorrent(ctx, id, patch)
}

func (s *Service) DeleteTorrent(ctx context.Context, id int64) error {
	return s.repo.DeleteTorrent(ctx, id)
}

func (s *Service) ListWarnings(ctx context.Context) ([]Warning, error) {
	return s.repo.ListWarnings(ctx)
}

func (s *Service) CreateWarning(ctx context.Context, warning Warning) (Warning, error) {
	return s.repo.CreateWarning(ctx, warning)
}

func (s *Service) ClearWarnings(ctx context.Context, tracker string) (int, error) {
	return s.repo.ClearWarnings(ctx, tracker)
}

func (s *Service) ListNews(ctx context.Context) ([]News, error) {
	return s.repo.ListNews(ctx)
}

func (s *Service) MarkNewsRead(ctx context.Context, id int64) error {
	return s.repo.MarkNewsRead(ctx, id)
}

func (s *Service) ListCredentials(ctx context.Context) ([]Credential, error) {
	return s.listTemplateCredentials(ctx)
}

func (s *Service) listTemplateCredentials(ctx context.Context) ([]Credential, error) {
	defaults := s.templateCredentialDefaults()
	if len(defaults) > 0 {
		if err := s.repo.EnsureCredentials(ctx, defaults); err != nil {
			return nil, err
		}
	}
	stored, err := s.repo.ListCredentials(ctx)
	if err != nil {
		return nil, err
	}
	if len(defaults) == 0 {
		return stored, nil
	}
	allowed := map[string]Credential{}
	order := make([]string, 0, len(defaults))
	for _, c := range defaults {
		tracker := strings.ToLower(strings.TrimSpace(c.Tracker))
		if tracker == "" {
			continue
		}
		allowed[tracker] = c
		order = append(order, tracker)
	}
	byTracker := map[string]Credential{}
	for _, c := range stored {
		tracker := strings.ToLower(strings.TrimSpace(c.Tracker))
		if _, ok := allowed[tracker]; !ok {
			continue
		}
		if c.Type == "" {
			c.Type = allowed[tracker].Type
		}
		if c.AccessMode == "" {
			c.AccessMode = allowed[tracker].AccessMode
		} else {
			c.AccessMode = NormalizeAccessMode(string(c.AccessMode))
		}
		c.Necessarily = allowed[tracker].Necessarily
		c.RequestDelaySeconds = NormalizeTrackerDelay(c.RequestDelaySeconds)
		byTracker[tracker] = c
	}
	out := make([]Credential, 0, len(order))
	for _, tracker := range order {
		if c, ok := byTracker[tracker]; ok {
			out = append(out, c)
		}
	}
	return out, nil
}

func (s *Service) templateCredentialDefaults() []Credential {
	if s == nil || s.runner == nil {
		return nil
	}
	infos := s.runner.ListTemplates()
	out := make([]Credential, 0, len(infos))
	for _, info := range infos {
		tracker := strings.ToLower(strings.TrimSpace(info.ID))
		if tracker == "" {
			continue
		}
		typeValue := TrackerTypeForum
		if strings.EqualFold(info.Kind, "rss") || strings.EqualFold(info.Kind, "series") || strings.EqualFold(info.Kind, "series_search") {
			typeValue = TrackerTypeRSS
		}
		mode := NormalizeAccessMode(info.DefaultAccessMode)
		// External template packs can still advertise the retired backend.
		// This is a default for NEW credentials, never a migration of stored values.
		if mode == "flaresolverr" {
			mode = AccessModeChromium
		}
		out = append(out, Credential{
			Tracker:             tracker,
			Type:                typeValue,
			AccessMode:          mode,
			Necessarily:         true,
			RequestDelaySeconds: 1,
		})
	}
	return out
}

func (s *Service) UpdateCredential(ctx context.Context, id int64, patch UpdateCredentialRequest) (Credential, error) {
	if patch.AccessMode != nil && (strings.TrimSpace(*patch.AccessMode) == "" || !supportedAccessMode(NormalizeAccessMode(*patch.AccessMode))) {
		return Credential{}, errUnsupportedAccessMode
	}
	if patch.RequestDelaySeconds != nil && (*patch.RequestDelaySeconds < 1 || *patch.RequestDelaySeconds > 3600) {
		return Credential{}, errors.New("request delay must be between 1 and 3600 seconds")
	}
	return s.repo.UpdateCredential(ctx, id, patch)
}

func (s *Service) CheckCredentialLogin(ctx context.Context, id int64, req CredentialLoginCheckRequest) (CredentialLoginCheckResult, error) {
	credentials, err := s.ListCredentials(ctx)
	if err != nil {
		return CredentialLoginCheckResult{}, err
	}
	for _, cred := range credentials {
		if cred.ID != id {
			continue
		}
		future, err := s.checks.Submit(ctx, s.trackerKey(cred.Tracker), "", func(workCtx context.Context) (any, error) {
			return s.checkCredentialLogin(workCtx, id, req)
		})
		if err != nil {
			return CredentialLoginCheckResult{}, err
		}
		value, err := future.Wait(ctx)
		if err != nil {
			return CredentialLoginCheckResult{}, err
		}
		return value.(CredentialLoginCheckResult), nil
	}
	return CredentialLoginCheckResult{}, ErrNotFound
}

func (s *Service) checkCredentialLogin(ctx context.Context, id int64, req CredentialLoginCheckRequest) (CredentialLoginCheckResult, error) {
	credentials, err := s.ListCredentials(ctx)
	if err != nil {
		return CredentialLoginCheckResult{}, err
	}
	var cred Credential
	for _, c := range credentials {
		if c.ID == id {
			cred = c
			break
		}
	}
	if cred.ID == 0 {
		return CredentialLoginCheckResult{}, ErrNotFound
	}
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return CredentialLoginCheckResult{}, err
	}
	mode := cred.AccessMode
	if strings.TrimSpace(req.AccessMode) != "" {
		mode = NormalizeAccessMode(req.AccessMode)
	}
	if mode == "" {
		mode = AccessModeNative
	}
	if !supportedAccessMode(mode) {
		return CredentialLoginCheckResult{}, errUnsupportedAccessMode
	}
	if mode == AccessModeChromium && s.browser == nil {
		return CredentialLoginCheckResult{}, errors.New("Chromium backend is not configured")
	}
	if mode == AccessModeChromium && req.OpenBrowser {
		target, e := s.runner.BrowserLoginTarget(cred.Tracker)
		if e != nil {
			return CredentialLoginCheckResult{}, e
		}
		kind, address, e := browserProxy(settings, cred)
		if e != nil {
			return CredentialLoginCheckResult{}, e
		}
		info, e := s.browser.ManualOpen(s.runner.TrackerScope(ctx, cred.Tracker, trackerRequestDelay(cred)), cred.Tracker, target.LoginURL, kind, address)
		if e != nil {
			return CredentialLoginCheckResult{}, e
		}
		return CredentialLoginCheckResult{Tracker: cred.Tracker, Mode: mode, Message: "Браузер открыт, опрос трекера приостановлен.", LoginURL: target.LoginURL, BrowserSessionID: info.ID, ViewerURL: info.ViewerURL}, nil
	}
	loginReq := sitetpl.LoginCheckRequest{
		Tracker: cred.Tracker,
		Credential: sitetpl.Credential{
			Login: cred.Login, Password: cred.Password, Passkey: cred.Passkey, Cookie: cred.Cookie, AccessMode: string(mode), UseProxy: cred.UseProxy,
		},
		Settings: sitetpl.Settings{
			UserAgent:    settings.UserAgent,
			Timeout:      time.Duration(settings.HTTPTimeoutSeconds) * time.Second,
			ProxyEnabled: settings.Proxy,
			ProxyType:    settings.ProxyType,
			ProxyAddress: settings.ProxyAddress,
			RequestDelay: trackerRequestDelay(cred),
		},
		OpenBrowser: false,
		Browser:     s.browser,
	}
	result, err := s.runner.CheckLogin(ctx, loginReq)
	if err != nil {
		var needs *browserbroker.NeedsInteractionError
		if errors.As(err, &needs) {
			s.recordWarning(ctx, Warning{Where: cred.Tracker, Tracker: cred.Tracker, Reason: needs.Message, ActionKind: "browser", ActionLabel: "Открыть браузер", ActionURL: needs.ViewerURL})
			return CredentialLoginCheckResult{Tracker: cred.Tracker, Mode: mode, Message: needs.Message, BrowserSessionID: needs.SessionID, ViewerURL: needs.ViewerURL}, nil
		}
		s.recordWarning(ctx, Warning{
			Where:   cred.Tracker,
			Tracker: cred.Tracker,
			Reason:  "Ошибка проверки логина: " + err.Error(),
		})
		return CredentialLoginCheckResult{}, err
	}
	if result.OK {
		if _, clearErr := s.repo.ClearWarnings(ctx, cred.Tracker); clearErr != nil {
			s.logger.Warn("failed to clear tracker warnings after successful login check", "tracker", cred.Tracker, "error", clearErr)
		}
	}
	if mode == AccessModeNative && result.SessionCookie != "" && result.SessionCookie != cred.Cookie {
		cookie := result.SessionCookie
		if _, saveErr := s.repo.UpdateCredential(ctx, cred.ID, UpdateCredentialRequest{Cookie: &cookie}); saveErr != nil {
			s.logger.Warn("failed to persist native tracker session", "tracker", cred.Tracker, "error", saveErr)
		} else {
			result.Message = strings.TrimSpace(result.Message + " Сессия сохранена.")
		}
	}
	return CredentialLoginCheckResult{
		OK:           result.OK,
		Tracker:      cred.Tracker,
		Mode:         mode,
		Message:      result.Message,
		LoginURL:     result.LoginURL,
		ProfilePath:  result.ProfilePath,
		SessionSaved: mode == AccessModeNative && result.SessionCookie != "",
	}, nil
}

func (s *Service) GetSettings(ctx context.Context) (Settings, error) {
	return s.repo.GetSettings(ctx)
}

func (s *Service) UpdateSettings(ctx context.Context, patch UpdateSettingsRequest) (Settings, error) {
	oldSettings, _ := s.repo.GetSettings(ctx)
	settings, err := s.repo.UpdateSettings(ctx, patch)
	if err != nil {
		return Settings{}, err
	}
	if strings.TrimSpace(oldSettings.TemplateDirectory) != strings.TrimSpace(settings.TemplateDirectory) {
		if _, loadErr := s.ReloadTemplatesFromSettings(ctx); loadErr != nil {
			s.logger.Warn("failed to reload templates after settings change", "error", loadErr)
		}
	}
	return settings, nil
}

func (s *Service) AddTorrentToClient(ctx context.Context, id int64, req TorrentAddToClientRequest) (TorrentAddToClientResult, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	item, err := s.repo.GetTorrent(ctx, id)
	if err != nil {
		return TorrentAddToClientResult{}, err
	}
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TorrentAddToClientResult{}, err
	}
	client, err := torrentclient.NewFromConfig(torrentclient.Config{
		Kind:           settings.TorrentClient,
		Address:        settings.TorrentAddress,
		Login:          settings.TorrentLogin,
		Password:       settings.TorrentPassword,
		Timeout:        time.Duration(settings.HTTPTimeoutSeconds) * time.Second,
		SessionCookie:  settings.TorrentSessionCookie,
		SessionExpires: settings.TorrentSessionCookieExpires,
	})
	if err != nil {
		return TorrentAddToClientResult{}, err
	}

	torrentURL := strings.TrimSpace(req.URL)
	if torrentURL == "" {
		return TorrentAddToClientResult{}, errors.New("torrent URL is required until site runner is connected")
	}
	savePath := strings.TrimSpace(req.SavePath)
	if savePath == "" {
		savePath = item.Path
	}
	if savePath == "" {
		savePath = settings.PathToDownload
	}
	deleteFiles := settings.DeleteOldFiles
	if req.DeleteFiles != nil {
		deleteFiles = *req.DeleteFiles
	}
	oldHash := ""
	if settings.DeleteDistribution {
		oldHash = strings.TrimSpace(item.Hash)
	}

	result, err := client.Add(ctx, torrentclient.AddRequest{
		ID:          item.ID,
		FileURL:     torrentURL,
		SavePath:    savePath,
		OldHash:     oldHash,
		Tracker:     item.Tracker,
		DeleteFiles: deleteFiles,
	})
	if sp, ok := client.(torrentclient.SessionProvider); ok {
		sess := sp.Session()
		if sess.Cookie != "" {
			if saveErr := s.repo.SaveTorrentClientSession(ctx, sess.Cookie, sess.Expires); saveErr != nil {
				s.logger.Warn("failed to persist torrent client session", "error", saveErr)
			}
		}
	}
	if err != nil {
		return TorrentAddToClientResult{}, err
	}

	if result.Hash != "" {
		item, err = s.repo.SetTorrentClientHash(ctx, item.ID, result.Hash)
		if err != nil {
			return TorrentAddToClientResult{}, err
		}
	}
	s.logger.Info("torrent item sent to client", "id", item.ID, "tracker", item.Tracker, "hash", result.Hash)
	return TorrentAddToClientResult{
		OK:      true,
		Client:  settings.TorrentClient,
		Hash:    result.Hash,
		Message: "Раздача отправлена в torrent-клиент, hash сохранён в теме.",
		Item:    item,
	}, nil
}

func (s *Service) ReloadTemplatesFromSettings(ctx context.Context) (TemplateUpdateResult, error) {
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TemplateUpdateResult{}, err
	}
	return s.reloadTemplatesFromDirectory(settings.TemplateDirectory)
}

func (s *Service) RunTemplateUpdate(ctx context.Context) error {
	_, err := s.UpdateTemplates(ctx)
	return err
}

func (s *Service) TemplatesStatus(ctx context.Context) (TemplatesStatus, error) {
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TemplatesStatus{}, err
	}
	infos := s.runner.ListTemplates()
	out := TemplatesStatus{
		SourceURL:             settings.TemplateSourceURL,
		Directory:             settings.TemplateDirectory,
		UpdateIntervalMinutes: settings.TemplateUpdateIntervalMinutes,
		Loaded:                len(infos),
		Templates:             make([]TrackerTemplateInfo, 0, len(infos)),
	}
	for _, info := range infos {
		out.Templates = append(out.Templates, TrackerTemplateInfo{
			ID:                info.ID,
			Name:              info.Name,
			Domains:           append([]string(nil), info.Domains...),
			Kind:              info.Kind,
			DefaultAccessMode: info.DefaultAccessMode,
			Source:            info.Source,
		})
	}
	return out, nil
}

func (s *Service) UpdateTemplates(ctx context.Context) (TemplateUpdateResult, error) {
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TemplateUpdateResult{}, err
	}
	res, err := sitetpl.UpdateTemplatesFromSource(ctx, settings.TemplateSourceURL, settings.TemplateDirectory, &http.Client{Timeout: time.Duration(settings.HTTPTimeoutSeconds) * time.Second})
	if err != nil {
		s.recordWarning(ctx, Warning{Where: "templates", Reason: "Ошибка обновления шаблонов: " + err.Error()})
		return TemplateUpdateResult{}, err
	}
	if !res.Skipped {
		if _, err := s.reloadTemplatesFromDirectory(settings.TemplateDirectory); err != nil {
			s.recordWarning(ctx, Warning{Where: "templates", Reason: "Ошибка загрузки шаблонов: " + err.Error()})
			return TemplateUpdateResult{}, err
		}
	}
	return templateUpdateResultFromSiteTPL(res), nil
}

func (s *Service) reloadTemplatesFromDirectory(dir string) (TemplateUpdateResult, error) {
	reg, loaded, err := sitetpl.LoadRegistryFromDirectory(dir)
	if err != nil {
		return TemplateUpdateResult{}, err
	}
	s.runner.SetRegistry(reg)
	return TemplateUpdateResult{Directory: loaded.Directory, Loaded: loaded.Loaded, Files: loaded.Files, Message: fmt.Sprintf("Загружено шаблонов: %d.", loaded.Loaded)}, nil
}

func templateUpdateResultFromSiteTPL(res sitetpl.UpdateTemplatesResult) TemplateUpdateResult {
	return TemplateUpdateResult{SourceURL: res.SourceURL, Directory: res.Directory, UpdatedAt: res.UpdatedAt, Loaded: res.Loaded, Files: res.Files, Skipped: res.Skipped, Message: res.Message}
}

func (s *Service) CheckTorrentClient(ctx context.Context, req TorrentClientCheckRequest) (TorrentClientCheckResult, error) {
	s.clientMu.Lock()
	defer s.clientMu.Unlock()
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TorrentClientCheckResult{}, err
	}

	clientKind := settings.TorrentClient
	if req.TorrentClient != nil {
		clientKind = *req.TorrentClient
	}
	address := settings.TorrentAddress
	if req.TorrentAddress != nil {
		address = *req.TorrentAddress
	}
	login := settings.TorrentLogin
	if req.TorrentLogin != nil {
		login = *req.TorrentLogin
	}
	password := settings.TorrentPassword
	if req.TorrentPassword != nil {
		password = *req.TorrentPassword
	}
	timeoutSeconds := settings.HTTPTimeoutSeconds
	if req.HTTPTimeoutSeconds != nil {
		timeoutSeconds = *req.HTTPTimeoutSeconds
	}
	if timeoutSeconds <= 0 {
		timeoutSeconds = 15
	}

	client, err := torrentclient.NewFromConfig(torrentclient.Config{
		Kind:           clientKind,
		Address:        address,
		Login:          login,
		Password:       password,
		Timeout:        time.Duration(timeoutSeconds) * time.Second,
		SessionCookie:  settings.TorrentSessionCookie,
		SessionExpires: settings.TorrentSessionCookieExpires,
	})
	if err != nil {
		return TorrentClientCheckResult{}, err
	}
	check, err := client.CheckConnection(ctx)
	if sp, ok := client.(torrentclient.SessionProvider); ok {
		sess := sp.Session()
		if sess.Cookie != "" {
			if saveErr := s.repo.SaveTorrentClientSession(ctx, sess.Cookie, sess.Expires); saveErr != nil {
				s.logger.Warn("failed to persist torrent client session", "error", saveErr)
			}
		}
	}
	if err != nil {
		return TorrentClientCheckResult{}, err
	}
	msg := "Соединение с torrent-клиентом установлено."
	if strings.TrimSpace(check.Version) != "" {
		msg += " Версия: " + strings.TrimSpace(check.Version) + "."
	}
	return TorrentClientCheckResult{
		OK:      true,
		Client:  clientKind,
		Version: check.Version,
		Message: msg,
	}, nil
}

// trackerKey resolves all aliases declared in a template to the same queue.
func (s *Service) trackerKey(tracker string) string {
	tracker = normalizeTracker(tracker)
	if tmpl, ok := s.runner.Registry().Get(tracker); ok {
		return tmpl.Site
	}
	return tracker
}

func (s *Service) RunMonitorOnce(ctx context.Context) error {
	items, err := s.repo.ListTorrents(ctx, "name", "asc", "")
	if err != nil {
		return err
	}
	groups := make(map[string][]TorrentItem)
	for _, item := range items {
		if item.Paused || item.Type != TrackerTypeForum {
			continue
		}
		key := s.trackerKey(item.Tracker)
		groups[key] = append(groups[key], item)
	}
	s.logger.Info("monitor cycle started", "items", len(items))
	var wg sync.WaitGroup
	for tracker, group := range groups {
		wg.Add(1)
		go func(tracker string, group []TorrentItem) {
			defer wg.Done()
			for _, item := range group {
				if ctx.Err() != nil {
					return
				}
				_, err := s.CheckTorrent(ctx, item.ID)
				var needs *browserbroker.NeedsInteractionError
				if errors.As(err, &needs) || errors.Is(err, errUnsupportedAccessMode) {
					s.logger.Warn("skipping tracker until manually resumed or access mode selected", "tracker", tracker)
					return
				}
				var status *trackerio.StatusError
				if errors.As(err, &status) && (status.Status == http.StatusTooManyRequests || status.Retry > 0) {
					s.logger.Warn("skipping remaining tracker items after rate limit", "tracker", tracker, "retry_after", status.Retry)
					return
				}
			}
		}(tracker, group)
	}
	wg.Wait()
	s.logger.Info("monitor cycle finished", "items", len(items))
	return ctx.Err()
}

func (s *Service) RunTorrentOnce(ctx context.Context, id int64) error {
	_, err := s.CheckTorrent(ctx, id)
	return err
}

// QueueTorrentCheck submits a newly added torrent without blocking the caller.
// The supplied context belongs to the scheduler, not the originating HTTP request.
func (s *Service) QueueTorrentCheck(ctx context.Context, id int64) error {
	_, err := s.submitTorrentCheck(ctx, id)
	return err
}

func (s *Service) submitTorrentCheck(ctx context.Context, id int64) (*trackerqueue.Future, error) {
	item, err := s.repo.GetTorrent(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.checks.Submit(ctx, s.trackerKey(item.Tracker), "torrent:"+strconv.FormatInt(id, 10), func(workCtx context.Context) (any, error) {
		result, err := s.checkTorrent(workCtx, id)
		if err != nil {
			s.logger.Warn("torrent check failed", "id", id, "tracker", item.Tracker, "error", err)
		} else if result.Updated {
			s.logger.Info("torrent update detected", "id", id, "tracker", item.Tracker, "title", result.Title, "torrent_bytes", result.TorrentSize)
		}
		return result, err
	})
}

func (s *Service) CheckTorrent(ctx context.Context, id int64) (TorrentCheckResult, error) {
	future, err := s.submitTorrentCheck(ctx, id)
	if err != nil {
		return TorrentCheckResult{}, err
	}
	value, err := future.Wait(ctx)
	if err != nil {
		return TorrentCheckResult{}, err
	}
	return value.(TorrentCheckResult), nil
}

// Reload the item inside the queue to avoid acting on stale torrent metadata.
func (s *Service) checkTorrent(ctx context.Context, id int64) (TorrentCheckResult, error) {
	item, err := s.repo.GetTorrent(ctx, id)
	if err != nil {
		return TorrentCheckResult{}, err
	}
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return TorrentCheckResult{}, err
	}
	credentials, err := s.ListCredentials(ctx)
	if err != nil {
		return TorrentCheckResult{}, err
	}
	tracker := s.trackerKey(item.Tracker)
	cred := findCredential(credentials, tracker)
	var browser sitetpl.BrowserPageFetcher
	mode := NormalizeAccessMode(string(cred.AccessMode))
	if !supportedAccessMode(mode) {
		return TorrentCheckResult{}, errUnsupportedAccessMode
	}
	if mode == AccessModeChromium {
		if s.browser == nil {
			return TorrentCheckResult{}, errors.New("Chromium backend is not configured")
		}
		browser = s.browser
	}
	result, err := s.runner.Check(ctx, sitetpl.CheckRequest{
		Item: sitetpl.Item{
			Tracker:     tracker,
			Name:        item.Name,
			URL:         item.URL,
			TorrentID:   item.TorrentID,
			UpdatedAt:   item.UpdatedAt,
			UpdateTitle: item.UpdateTitle,
		},
		Credential: sitetpl.Credential{Login: cred.Login, Password: cred.Password, Passkey: cred.Passkey, Cookie: cred.Cookie, AccessMode: string(cred.AccessMode), UseProxy: cred.UseProxy},
		Settings: sitetpl.Settings{
			UserAgent:    settings.UserAgent,
			Timeout:      time.Duration(settings.HTTPTimeoutSeconds) * time.Second,
			ProxyEnabled: settings.Proxy,
			ProxyType:    settings.ProxyType,
			ProxyAddress: settings.ProxyAddress,
			RequestDelay: trackerRequestDelay(cred),
		},
		Browser: browser,
	})
	if err != nil {
		s.handleTorrentCheckError(ctx, item, err)
		return TorrentCheckResult{}, err
	}

	// A metadata-only tracker template is fine without a torrent client, but an
	// enabled client must not silently acknowledge an update without torrent data.
	if result.Updated && torrentClientConfigured(settings) && len(result.TorrentData) == 0 {
		missing := errors.New("tracker template did not provide a .torrent download")
		s.handleTorrentCheckError(ctx, item, missing)
		return TorrentCheckResult{}, missing
	}

	clientHash := strings.TrimSpace(item.Hash)
	clientAddOK := false
	if len(result.TorrentData) > 0 && torrentClientConfigured(settings) {
		if err := func() error {
			// Different trackers now run concurrently, but qBittorrent's session
			// and add/replace sequence must not race with another upload.
			s.clientMu.Lock()
			defer s.clientMu.Unlock()
			// A previous upload may have refreshed the shared client session.
			if latest, err := s.repo.GetSettings(ctx); err == nil {
				settings.TorrentSessionCookie = latest.TorrentSessionCookie
				settings.TorrentSessionCookieExpires = latest.TorrentSessionCookieExpires
			}
			client, err := torrentclient.NewFromConfig(torrentclient.Config{
				Kind:           settings.TorrentClient,
				Address:        settings.TorrentAddress,
				Login:          settings.TorrentLogin,
				Password:       settings.TorrentPassword,
				Timeout:        time.Duration(settings.HTTPTimeoutSeconds) * time.Second,
				SessionCookie:  settings.TorrentSessionCookie,
				SessionExpires: settings.TorrentSessionCookieExpires,
			})
			if err != nil {
				s.handleTorrentCheckError(ctx, item, fmt.Errorf("torrent client initialization: %w", err))
				return err
			}
			deleteFiles := settings.DeleteOldFiles
			oldHash := ""
			if settings.DeleteDistribution {
				oldHash = strings.TrimSpace(item.Hash)
			}
			savePath := strings.TrimSpace(item.Path)
			if savePath == "" {
				savePath = settings.PathToDownload
			}
			add, addErr := client.Add(ctx, torrentclient.AddRequest{
				ID: item.ID, FileData: result.TorrentData, FileName: item.Tracker + "-" + item.TorrentID + ".torrent", SavePath: savePath, OldHash: oldHash, Tracker: item.Tracker, DeleteFiles: deleteFiles,
			})
			if sp, ok := client.(torrentclient.SessionProvider); ok {
				sess := sp.Session()
				if sess.Cookie != "" {
					if saveErr := s.repo.SaveTorrentClientSession(ctx, sess.Cookie, sess.Expires); saveErr != nil {
						s.logger.Warn("failed to persist torrent client session", "error", saveErr)
					}
				}
			}
			if addErr != nil {
				s.handleTorrentCheckError(ctx, item, fmt.Errorf("torrent client upload: %w", addErr))
				return addErr
			}
			clientAddOK = true
			if add.Hash != "" {
				clientHash = add.Hash
				updated, hashErr := s.repo.SetTorrentClientHash(ctx, item.ID, add.Hash)
				if hashErr != nil {
					return hashErr
				}
				item = updated
			}
			return nil
		}(); err != nil {
			return TorrentCheckResult{}, err
		}
	}

	// Commit the observed title and timestamp only after the torrent was
	// downloaded and accepted by the configured torrent client. Otherwise
	// a failed upload makes the next check silently skip the same release.
	patch := UpdateTorrentRequest{}
	if strings.TrimSpace(result.Title) != "" && item.UpdateTitle && result.Title != item.Name {
		title := result.Title
		patch.Name = &title
	}
	if result.UpdatedAt != nil {
		patch.UpdatedAt = result.UpdatedAt
	}
	closed := result.Closed
	patch.Closed = &closed
	hasError := false
	patch.HasError = &hasError
	if patch.Name != nil || patch.UpdatedAt != nil || patch.Closed != nil || patch.HasError != nil {
		updated, saveErr := s.repo.UpdateTorrent(ctx, item.ID, patch)
		if saveErr != nil {
			return TorrentCheckResult{}, fmt.Errorf("persist torrent check state: %w", saveErr)
		}
		item = updated
	}

	if _, clearErr := s.repo.ClearWarnings(ctx, item.Tracker); clearErr != nil {
		s.logger.Warn("failed to clear tracker warnings after successful check", "tracker", item.Tracker, "error", clearErr)
	}

	if result.Updated && strings.TrimSpace(settings.PostUpdateScript) != "" {
		if hookErr := s.runPostUpdateScript(ctx, settings, item, result, clientHash, clientAddOK); hookErr != nil {
			id := item.ID
			s.recordWarning(ctx, Warning{
				Where:     item.Tracker,
				Tracker:   item.Tracker,
				TorrentID: &id,
				Reason:    "Ошибка скрипта после обновления: " + hookErr.Error(),
			})
			hasError := true
			if _, saveErr := s.repo.UpdateTorrent(ctx, item.ID, UpdateTorrentRequest{HasError: &hasError}); saveErr != nil {
				s.logger.Warn("failed to mark torrent as errored after post-update hook", "id", item.ID, "tracker", item.Tracker, "error", saveErr)
			}
			return TorrentCheckResult{}, hookErr
		}
	}

	if result.Updated {
		s.notifyTorrentUpdate(ctx, settings, item, result, clientHash)
	}

	out := TorrentCheckResult{
		OK:          true,
		Updated:     result.Updated,
		Title:       result.Title,
		UpdatedAt:   result.UpdatedAt,
		Closed:      result.Closed,
		Message:     result.Message,
		TorrentSize: len(result.TorrentData),
	}
	return out, nil
}

func torrentClientConfigured(settings Settings) bool {
	return settings.UseTorrent && strings.TrimSpace(settings.TorrentClient) != ""
}

func (s *Service) runPostUpdateScript(ctx context.Context, settings Settings, item TorrentItem, result sitetpl.CheckResult, clientHash string, clientAddOK bool) error {
	script := strings.TrimSpace(settings.PostUpdateScript)
	if script == "" {
		return nil
	}

	torrentFile := ""
	if len(result.TorrentData) > 0 {
		f, err := os.CreateTemp("", "torrentmonitor-*.torrent")
		if err != nil {
			return fmt.Errorf("create temp torrent file: %w", err)
		}
		torrentFile = f.Name()
		if _, err := f.Write(result.TorrentData); err != nil {
			_ = f.Close()
			_ = os.Remove(torrentFile)
			return fmt.Errorf("write temp torrent file: %w", err)
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(torrentFile)
			return fmt.Errorf("close temp torrent file: %w", err)
		}
		defer os.Remove(torrentFile)
	}

	savePath := strings.TrimSpace(item.Path)
	if savePath == "" {
		savePath = settings.PathToDownload
	}
	if clientHash == "" {
		clientHash = strings.TrimSpace(item.Hash)
	}

	hookCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(hookCtx, "/bin/sh", "-c", script)
	cmd.Env = postUpdateEnv(os.Environ(), settings, item, result, clientHash, savePath, torrentFile, clientAddOK)
	output, err := cmd.CombinedOutput()
	if hookCtx.Err() == context.DeadlineExceeded {
		return errors.New("script timeout after 5m")
	}
	if err != nil {
		msg := strings.TrimSpace(string(output))
		if msg != "" {
			return fmt.Errorf("%w: %s", err, truncateForWarning(msg, 2000))
		}
		return err
	}
	if len(output) > 0 {
		s.logger.Info("post-update script finished", "id", item.ID, "tracker", item.Tracker, "output", truncateForWarning(strings.TrimSpace(string(output)), 500))
	} else {
		s.logger.Info("post-update script finished", "id", item.ID, "tracker", item.Tracker)
	}
	return nil
}

func postUpdateEnv(base []string, settings Settings, item TorrentItem, result sitetpl.CheckResult, clientHash, savePath, torrentFile string, clientAddOK bool) []string {
	updatedAt := ""
	if result.UpdatedAt != nil {
		updatedAt = result.UpdatedAt.Format(time.RFC3339)
	} else if item.UpdatedAt != nil {
		updatedAt = item.UpdatedAt.Format(time.RFC3339)
	}
	name := item.Name
	if strings.TrimSpace(result.Title) != "" {
		name = result.Title
	}
	client := strings.TrimSpace(settings.TorrentClient)
	clientEnabled := torrentClientConfigured(settings)
	if !clientEnabled {
		client = ""
		clientAddOK = false
	}
	vars := map[string]string{
		"TM_TORRENT_DB_ID":          strconv.FormatInt(item.ID, 10),
		"TM_TORRENT_ID":             item.TorrentID,
		"TM_TORRENT_TRACKER":        item.Tracker,
		"TM_TORRENT_NAME":           name,
		"TM_TORRENT_TITLE":          name,
		"TM_TORRENT_URL":            item.URL,
		"TM_TORRENT_PATH":           item.Path,
		"TM_TORRENT_SAVE_PATH":      savePath,
		"TM_SAVE_PATH":              savePath,
		"TM_TORRENT_HASH":           clientHash,
		"TM_TORRENT_UPDATED_AT":     updatedAt,
		"TM_TORRENT_CLOSED":         strconv.FormatBool(result.Closed),
		"TM_TORRENT_UPDATED":        strconv.FormatBool(result.Updated),
		"TM_TORRENT_FILE":           torrentFile,
		"TM_TORRENT_FILE_SIZE":      strconv.Itoa(len(result.TorrentData)),
		"TM_CLIENT":                 client,
		"TM_TORRENT_CLIENT":         client,
		"TM_TORRENT_CLIENT_ENABLED": strconv.FormatBool(clientEnabled),
		"TM_TORRENT_CLIENT_ADD_OK":  strconv.FormatBool(clientAddOK),
		"TM_TORRENT_CLIENT_HASH":    clientHash,
	}
	out := append([]string{}, base...)
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	return out
}

func truncateForWarning(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func (s *Service) recordWarning(ctx context.Context, warning Warning) {
	if strings.TrimSpace(warning.Where) == "" {
		warning.Where = "system"
	}
	if strings.TrimSpace(warning.Tracker) == "" && strings.TrimSpace(warning.Where) != "system" {
		warning.Tracker = warning.Where
	}
	if warning.Time.IsZero() {
		warning.Time = time.Now()
	}
	created, err := s.repo.CreateWarning(ctx, warning)
	if err != nil {
		s.logger.Warn("failed to record warning", "where", warning.Where, "error", err)
		return
	}
	settings, settingsErr := s.repo.GetSettings(ctx)
	if settingsErr != nil {
		s.logger.Warn("failed to load settings for warning notification", "where", warning.Where, "error", settingsErr)
		return
	}
	s.notifyWarning(ctx, settings, created)
}

func (s *Service) TestNotification(ctx context.Context, req NotificationTestRequest) (NotificationTestResult, error) {
	settings, err := s.repo.GetSettings(ctx)
	if err != nil {
		return NotificationTestResult{}, err
	}
	if req.TelegramBotToken != nil && strings.TrimSpace(*req.TelegramBotToken) != "" {
		settings.TelegramBotToken = strings.TrimSpace(*req.TelegramBotToken)
	}
	if req.TelegramChatID != nil {
		settings.TelegramChatID = strings.TrimSpace(*req.TelegramChatID)
	}
	if req.TelegramThreadID != nil {
		settings.TelegramThreadID = strings.TrimSpace(*req.TelegramThreadID)
	}
	if req.TelegramSilent != nil {
		settings.TelegramSilent = *req.TelegramSilent
	}
	if req.TelegramUseProxy != nil {
		settings.TelegramUseProxy = *req.TelegramUseProxy
	}
	if req.Proxy != nil {
		settings.Proxy = *req.Proxy
	}
	if req.ProxyAddress != nil {
		settings.ProxyAddress = strings.TrimSpace(*req.ProxyAddress)
	}
	if req.ProxyType != nil {
		settings.ProxyType = strings.TrimSpace(*req.ProxyType)
	}
	n, err := s.telegramNotifier(settings)
	if err != nil {
		return NotificationTestResult{}, err
	}
	if err := n.Send(ctx, notify.TelegramMessage{Text: "TorrentMonitor: тестовое Telegram-уведомление отправлено."}); err != nil {
		return NotificationTestResult{}, err
	}
	return NotificationTestResult{OK: true, Channel: "telegram", Message: "Telegram-уведомление отправлено."}, nil
}

func (s *Service) notifyWarning(ctx context.Context, settings Settings, warning Warning) {
	if !settings.Send || !settings.SendWarning || !settings.TelegramEnabled {
		return
	}
	n, err := s.telegramNotifier(settings)
	if err != nil {
		s.logger.Warn("telegram warning notification is not configured", "error", err)
		return
	}
	where := strings.TrimSpace(warning.Where)
	if warning.Tracker != "" {
		where = warning.Tracker
	}
	if where == "" {
		where = "system"
	}
	text := "⚠️ TorrentMonitor: ошибка\n" +
		"Где: " + where + "\n" +
		"Время: " + warning.Time.Format("2006-01-02 15:04:05") + "\n" +
		truncateForWarning(strings.TrimSpace(warning.Reason), 3000)
	if warning.TorrentID != nil {
		text += "\nТема ID: " + strconv.FormatInt(*warning.TorrentID, 10)
	}
	msg := notify.TelegramMessage{Text: text}
	if url := s.notificationActionURL(settings, warning.ActionURL); url != "" && strings.TrimSpace(warning.ActionLabel) != "" {
		msg.Button = &notify.Button{Label: warning.ActionLabel, URL: url}
	}
	if err := n.Send(ctx, msg); err != nil {
		s.logger.Warn("failed to send telegram warning notification", "where", warning.Where, "error", err)
	}
}

func (s *Service) notifyTorrentUpdate(ctx context.Context, settings Settings, item TorrentItem, result sitetpl.CheckResult, clientHash string) {
	if !settings.Send || !settings.SendUpdate || !settings.TelegramEnabled {
		return
	}
	n, err := s.telegramNotifier(settings)
	if err != nil {
		s.logger.Warn("telegram update notification is not configured", "error", err)
		return
	}
	title := strings.TrimSpace(result.Title)
	if title == "" {
		title = strings.TrimSpace(item.Name)
	}
	updatedAt := "—"
	if result.UpdatedAt != nil {
		updatedAt = result.UpdatedAt.Format("2006-01-02 15:04:05")
	}
	lines := []string{
		"✅ TorrentMonitor: раздача обновлена",
		"Трекер: " + item.Tracker,
		"Название: " + title,
		"Дата обновления: " + updatedAt,
	}
	if item.TorrentID != "" {
		lines = append(lines, "Torrent ID: "+item.TorrentID)
	}
	if clientHash != "" {
		lines = append(lines, "Hash: "+clientHash)
	}
	if len(result.TorrentData) > 0 {
		lines = append(lines, "Размер .torrent: "+strconv.Itoa(len(result.TorrentData))+" байт")
	}
	msg := notify.TelegramMessage{Text: strings.Join(lines, "\n")}
	if strings.TrimSpace(item.URL) != "" {
		msg.Button = &notify.Button{Label: "Открыть тему", URL: item.URL}
	}
	if err := n.Send(ctx, msg); err != nil {
		s.logger.Warn("failed to send telegram update notification", "id", item.ID, "tracker", item.Tracker, "error", err)
	}
}

func (s *Service) telegramNotifier(settings Settings) (*notify.TelegramNotifier, error) {
	return notify.NewTelegram(notify.TelegramConfig{
		BotToken:     settings.TelegramBotToken,
		ChatID:       settings.TelegramChatID,
		ThreadID:     settings.TelegramThreadID,
		Silent:       settings.TelegramSilent,
		UseProxy:     settings.Proxy || settings.TelegramUseProxy,
		ProxyType:    settings.ProxyType,
		ProxyAddress: settings.ProxyAddress,
		Timeout:      time.Duration(settings.HTTPTimeoutSeconds) * time.Second,
	})
}

func (s *Service) notificationActionURL(settings Settings, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "http://") || strings.HasPrefix(raw, "https://") {
		return raw
	}
	base := strings.TrimSpace(settings.ServerAddress)
	if base == "" {
		return ""
	}
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(raw, "/")
}

func (s *Service) handleTorrentCheckError(ctx context.Context, item TorrentItem, err error) {
	id := item.ID
	warning := Warning{
		Where:     item.Tracker,
		Tracker:   item.Tracker,
		TorrentID: &id,
		Reason:    "Ошибка проверки темы: " + err.Error(),
	}
	var needs *browserbroker.NeedsInteractionError
	if errors.As(err, &needs) {
		warning.ActionKind = "browser"
		warning.ActionLabel = "Открыть браузер"
		warning.ActionURL = needs.ViewerURL
	}
	s.recordWarning(ctx, warning)
	hasError := true
	if _, saveErr := s.repo.UpdateTorrent(ctx, item.ID, UpdateTorrentRequest{HasError: &hasError}); saveErr != nil {
		s.logger.Warn("failed to mark torrent as errored", "id", item.ID, "tracker", item.Tracker, "error", saveErr)
	}
}

func findCredential(credentials []Credential, tracker string) Credential {
	for _, c := range credentials {
		if strings.EqualFold(c.Tracker, tracker) {
			return c
		}
	}
	return Credential{}
}

func parseTrackerURL(raw string) (tracker string, torrentID string, err error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", "", errors.New("invalid url")
	}

	host := strings.TrimPrefix(strings.ToLower(u.Host), "www.")
	host = normalizeTracker(host)

	switch host {
	case "rutor.is":
		re := regexp.MustCompile(`\d{4,8}`)
		torrentID = re.FindString(u.Path)
	case "anidub.com", "riperam.org":
		torrentID = strings.TrimSpace(u.Path)
	case "animelayer.ru":
		path := strings.TrimPrefix(u.Path, "/torrent")
		torrentID = strings.Trim(path, "/")
	case "casstudio.tk", "rutracker.org", "tapochek.net", "nnmclub.to":
		torrentID = u.Query().Get("t")
	default:
		torrentID = firstQueryValue(u)
	}

	if torrentID == "" {
		return "", "", errors.New("cannot extract torrent id")
	}
	return host, torrentID, nil
}

func firstQueryValue(u *url.URL) string {
	for _, values := range u.Query() {
		if len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func normalizeTracker(tracker string) string {
	tracker = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(tracker)), "www.")
	switch tracker {
	case "tr.anidub.com":
		return "anidub.com"
	case "baibako.tv":
		return "baibako.tv_forum"
	default:
		return tracker
	}
}

func BuildTrackerURL(tracker, id string) string {
	switch tracker {
	case "rutracker.org", "nnmclub.to", "pornolab.net", "rustorka.com", "tfile.cc":
		scheme := "http"
		if tracker == "rutracker.org" || tracker == "nnmclub.to" {
			scheme = "https"
		}
		return fmt.Sprintf("%s://%s/forum/viewtopic.php?t=%s", scheme, tracker, id)
	case "tapochek.net":
		return fmt.Sprintf("https://tapochek.net/viewtopic.php?t=%s", url.QueryEscape(id))
	case "kinozal.me", "kinozal.tv", "kinozal.guru":
		return fmt.Sprintf("http://%s/details.php?id=%s", tracker, id)
	case "rutor.is", "animelayer.ru":
		return fmt.Sprintf("http://%s/torrent/%s", tracker, id)
	case "anidub.com":
		return fmt.Sprintf("https://tr.anidub.com/%s", strings.TrimPrefix(id, "/"))
	case "riperam.org":
		return "http://riperam.org" + id
	case "baibako.tv_forum":
		return fmt.Sprintf("http://baibako.tv/details.php?id=%s", id)
	default:
		return ""
	}
}

func qualityFor(tracker string, hd int) *string {
	q := "sd"
	if tracker == "lostfilm.tv" || tracker == "lostfilm-mirror" {
		if hd == 1 {
			q = "1080"
		} else if hd == 2 {
			q = "720"
		}
		return &q
	}
	if hd == 1 {
		q = "720"
	} else if hd == 2 {
		q = "1080"
	}
	return &q
}

var errUnsupportedAccessMode = errors.New("Режим доступа трекера больше не поддерживается. Выберите Native или Chromium вручную.")

func supportedAccessMode(mode AccessMode) bool {
	return mode == AccessModeNative || mode == AccessModeChromium
}
func browserProxy(s Settings, c Credential) (string, string, error) {
	if !s.Proxy && !c.UseProxy {
		return "", "", nil
	}
	if strings.TrimSpace(s.ProxyAddress) == "" {
		return "", "", errors.New("proxy is enabled but proxy address is empty")
	}
	kind := s.ProxyType
	if strings.TrimSpace(kind) == "" {
		kind = "http"
	}
	return kind, s.ProxyAddress, nil
}
