package sitetpl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"torrentmonitor-go/internal/trackerio"
)

type siteAccess interface {
	Prepare(ctx context.Context, vars map[string]string, settings Settings) error
	FetchPage(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error)
	DownloadTorrent(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error)
	SessionCookie() string
}

func (r *Runner) newSiteAccess(tmpl Template, client *http.Client, cred Credential, browser BrowserPageFetcher, settings Settings) (siteAccess, error) {
	switch normalizeAccessMode(cred.AccessMode) {
	case "flaresolverr":
		if browser == nil {
			return nil, errors.New("flaresolverr access mode requires FlareSolverr")
		}
		return &flareSolverrSiteAccess{tmpl: tmpl, browser: browser, cred: cred}, nil
	case "native":
		fallthrough
	default:
		session, err := r.nativeSessionFor(tmpl, cred, settings)
		if err != nil {
			return nil, err
		}
		withSession := *client
		withSession.Jar = session.jar
		return &nativeSiteAccess{runner: r, tmpl: tmpl, client: &withSession, cred: cred, session: session}, nil
	}
}

func normalizeAccessMode(mode string) string {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "flaresolverr", "chromium", "browser":
		return "flaresolverr"
	default:
		return "native"
	}
}

var errUnexpectedPage = errors.New("success markers were not found")

// Keep a separate cookie jar for each tracker and invalidate it when its
// credentials or proxy settings change. Never reapply a stale DB cookie to
// a working in-memory session on every torrent.
type nativeSession struct {
	mu                      sync.Mutex
	cred                    Credential
	proxyEnabled            bool
	proxyType, proxyAddress string
	baseURL                 string
	jar                     http.CookieJar
	validUntil              time.Time
}

func (r *Runner) nativeSessionFor(tmpl Template, cred Credential, settings Settings) (*nativeSession, error) {
	r.nativeMu.Lock()
	defer r.nativeMu.Unlock()
	if r.nativeSessions == nil {
		r.nativeSessions = make(map[string]*nativeSession)
	}
	s := r.nativeSessions[tmpl.Site]
	if s != nil && s.cred == cred && s.proxyEnabled == settings.ProxyEnabled && s.proxyType == settings.ProxyType && s.proxyAddress == settings.ProxyAddress && s.baseURL == tmpl.HTTP.BaseURL {
		return s, nil
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	if err := applyCredentialCookies(&http.Client{Jar: jar}, tmpl, cred.Cookie); err != nil {
		return nil, err
	}
	s = &nativeSession{cred: cred, proxyEnabled: settings.ProxyEnabled, proxyType: settings.ProxyType, proxyAddress: settings.ProxyAddress, baseURL: tmpl.HTTP.BaseURL, jar: jar}
	r.nativeSessions[tmpl.Site] = s
	return s, nil
}

type nativeSiteAccess struct {
	runner  *Runner
	tmpl    Template
	client  *http.Client
	cred    Credential
	session *nativeSession
}

func (a *nativeSiteAccess) Prepare(ctx context.Context, vars map[string]string, settings Settings) error {
	_, err := a.prepare(ctx, vars, settings, false)
	return err
}

func (a *nativeSiteAccess) prepare(ctx context.Context, vars map[string]string, settings Settings, force bool) (bool, error) {
	a.session.mu.Lock()
	defer a.session.mu.Unlock()
	if !force && time.Now().Before(a.session.validUntil) && a.SessionCookie() != "" {
		return false, nil
	}
	a.session.validUntil = time.Time{}
	if a.tmpl.Auth.Check != nil && (force || a.SessionCookie() != "") {
		if _, err := a.runner.do(ctx, a.client, *a.tmpl.Auth.Check, vars, settings); err == nil {
			a.session.validUntil = time.Now().Add(5 * time.Minute)
			return false, nil
		} else if !authRejected(err) {
			return false, err
		}
	}
	if a.tmpl.Auth.Login == nil || strings.TrimSpace(a.cred.Login) == "" {
		if force {
			return false, errors.New("no authorized native session or login credentials")
		}
		return false, nil
	}
	if force && strings.TrimSpace(a.cred.Password) == "" {
		return false, errors.New("login and password are required for native mode")
	}
	if _, err := a.runner.do(ctx, a.client, *a.tmpl.Auth.Login, vars, settings); err != nil {
		return false, fmt.Errorf("auth login: %w", err)
	}
	// A manual check must confirm the new session explicitly.
	if force && a.tmpl.Auth.Check != nil {
		if _, err := a.runner.do(ctx, a.client, *a.tmpl.Auth.Check, vars, settings); err != nil {
			return false, fmt.Errorf("native login check: %w", err)
		}
	}
	a.session.validUntil = time.Now().Add(5 * time.Minute)
	return true, nil
}

func authRejected(err error) bool {
	var status *trackerio.StatusError
	return errors.Is(err, errUnexpectedPage) || (errors.As(err, &status) && status.Status == http.StatusUnauthorized)
}

func (a *nativeSiteAccess) invalidate() {
	a.session.mu.Lock()
	a.session.validUntil = time.Time{}
	a.session.mu.Unlock()
}

func (a *nativeSiteAccess) FetchPage(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error) {
	originalSuccess := spec.Success
	spec.Success = MatchRules{}
	loggedOut := renderMatchRules(a.tmpl.Auth.LoggedOut, vars)
	fetch := func() ([]byte, bool, bool, error) {
		data, err := a.runner.do(ctx, a.client, spec, vars, settings)
		if err != nil {
			return nil, false, authRejected(err), err
		}
		if matchRulesDefined(loggedOut) && matchSuccess(string(data), loggedOut) {
			return nil, true, true, errors.New("tracker returned a logged-out page")
		}
		if !matchSuccess(string(data), renderMatchRules(originalSuccess, vars)) {
			return nil, true, false, fmt.Errorf("%w in %s", errUnexpectedPage, render(spec.URL, vars))
		}
		if err := validateTemplatePage(a.tmpl, data); err != nil {
			return nil, true, false, err
		}
		return data, true, false, nil
	}
	data, receivedPage, rejected, err := fetch()
	if err == nil {
		return data, nil
	}
	a.invalidate()
	// An expired session must not lose the current topic just because its
	// previous authorization was cached. Check authentication once on an
	// unexpected page, and retry the topic only after a confirmed re-login
	// (or an explicit logged-out response). Do not retry network/rate errors.
	if a.tmpl.Auth.Login == nil || strings.TrimSpace(a.cred.Login) == "" {
		return nil, err
	}
	if ctx.Err() != nil || (!rejected && (!receivedPage || a.tmpl.Auth.Check == nil)) {
		return nil, err
	}
	loggedIn, authErr := a.prepare(ctx, vars, settings, true)
	if authErr != nil {
		return nil, authErr
	}
	if !loggedIn && !rejected {
		return nil, err
	}
	data, _, _, err = fetch()
	if err != nil {
		a.invalidate()
	}
	return data, err
}

func (a *nativeSiteAccess) DownloadTorrent(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error) {
	data, err := a.runner.do(ctx, a.client, spec, vars, settings)
	if err != nil {
		a.invalidate()
	}
	return data, err
}

func (a *nativeSiteAccess) SessionCookie() string {
	return cookieHeaderForTemplate(a.client, a.tmpl)
}

type flareSolverrSiteAccess struct {
	tmpl    Template
	browser BrowserPageFetcher
	cred    Credential
}

func (a *flareSolverrSiteAccess) Prepare(ctx context.Context, vars map[string]string, settings Settings) error {
	if a.browser == nil {
		return errors.New("flaresolverr access mode requires FlareSolverr")
	}
	if a.tmpl.Auth.Check != nil {
		authorized, err := a.authCheck(ctx, vars, settings)
		if err != nil {
			return fmt.Errorf("flaresolverr auth check: %w", err)
		}
		if authorized {
			return nil
		}
	}
	if a.tmpl.Auth.Login == nil {
		return errors.New("FlareSolverr session is not authorized on tracker")
	}
	if err := a.login(ctx, vars, settings); err != nil {
		return err
	}
	if a.tmpl.Auth.Check != nil {
		authorized, err := a.authCheck(ctx, vars, settings)
		if err != nil {
			return fmt.Errorf("flaresolverr login check: %w", err)
		}
		if !authorized {
			return errors.New("FlareSolverr session is not authorized on tracker")
		}
	}
	return nil
}

func (a *flareSolverrSiteAccess) authCheck(ctx context.Context, vars map[string]string, settings Settings) (bool, error) {
	if a.tmpl.Auth.Check == nil {
		return false, nil
	}
	spec := *a.tmpl.Auth.Check
	success := renderMatchRules(spec.Success, vars)
	spec.Success = MatchRules{}
	data, err := a.request(ctx, spec, vars, settings)
	if err != nil {
		return false, err
	}
	return matchSuccess(string(data), success), nil
}

func (a *flareSolverrSiteAccess) login(ctx context.Context, vars map[string]string, settings Settings) error {
	if a.tmpl.Auth.Login == nil {
		return errors.New("site template has no FlareSolverr login flow")
	}
	if strings.TrimSpace(a.cred.Login) == "" || strings.TrimSpace(a.cred.Password) == "" {
		return errors.New("login and password are required for FlareSolverr mode")
	}
	if _, err := a.request(ctx, *a.tmpl.Auth.Login, vars, settings); err != nil {
		return fmt.Errorf("flaresolverr login: %w", err)
	}
	return nil
}

func (a *flareSolverrSiteAccess) preparePost(ctx context.Context, spec HTTPRequest, rawURL string, vars map[string]string, settings Settings) (HTTPRequest, bool, error) {
	cfg := spec.Captcha
	if cfg == nil {
		return spec, false, nil
	}
	if !strings.EqualFold(strings.TrimSpace(cfg.Type), "turnstile") {
		return HTTPRequest{}, false, fmt.Errorf("unsupported captcha type %q", cfg.Type)
	}
	if cfg.TabsTillVerify <= 0 {
		return HTTPRequest{}, false, errors.New("turnstile tabs_till_verify must be greater than zero")
	}
	solver, ok := a.browser.(BrowserTurnstileSolver)
	if !ok {
		return HTTPRequest{}, false, errors.New("configured browser backend does not support Turnstile solving")
	}
	preflightURL := strings.TrimSpace(render(cfg.URL, vars))
	if preflightURL == "" {
		preflightURL = strings.TrimSpace(rawURL)
	}
	if preflightURL == "" {
		return HTTPRequest{}, false, errors.New("turnstile preflight URL is empty")
	}
	proxyType, proxyAddress := a.proxy(settings)
	token, err := solver.SolveTurnstile(
		ctx,
		a.tmpl.Site,
		preflightURL,
		a.requestCookies(spec, vars),
		cfg.TabsTillVerify,
		settings.Timeout,
		proxyType,
		proxyAddress,
	)
	if err != nil {
		return HTTPRequest{}, false, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return HTTPRequest{}, false, errors.New("turnstile token was not returned")
	}
	field := strings.TrimSpace(cfg.FormField)
	if field == "" {
		field = "cf-turnstile-response"
	}
	form := make(map[string]string, len(spec.Form)+1)
	for k, v := range spec.Form {
		form[k] = v
	}
	form[field] = token
	spec.Form = form
	return spec, true, nil
}

func (a *flareSolverrSiteAccess) FetchPage(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error) {
	originalSuccess := spec.Success
	spec.Success = MatchRules{}
	data, err := a.request(ctx, spec, vars, settings)
	if err != nil {
		return nil, err
	}
	loggedOut := renderMatchRules(a.tmpl.Auth.LoggedOut, vars)
	if matchRulesDefined(loggedOut) && matchSuccess(string(data), loggedOut) {
		if err := a.login(ctx, vars, settings); err != nil {
			return nil, err
		}
		data, err = a.request(ctx, spec, vars, settings)
		if err != nil {
			return nil, err
		}
		if matchSuccess(string(data), loggedOut) {
			return nil, errors.New("tracker is still logged out after FlareSolverr login")
		}
	}
	if !matchSuccess(string(data), renderMatchRules(originalSuccess, vars)) {
		return nil, fmt.Errorf("success markers were not found in %s", render(spec.URL, vars))
	}
	if err := validateTemplatePage(a.tmpl, data); err != nil {
		return nil, err
	}
	return data, nil
}

func (a *flareSolverrSiteAccess) request(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error) {
	if a.browser == nil {
		return nil, errors.New("flaresolverr access mode requires FlareSolverr")
	}
	method := strings.ToUpper(strings.TrimSpace(spec.Method))
	if method == "" {
		method = http.MethodGet
	}
	rawURL := render(spec.URL, vars)
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("FlareSolverr request URL is empty")
	}
	proxyType, proxyAddress := a.proxy(settings)
	if requester, ok := a.browser.(BrowserRequester); ok {
		preflightDone := false
		if method == http.MethodPost {
			var err error
			spec, preflightDone, err = a.preparePost(ctx, spec, rawURL, vars, settings)
			if err != nil {
				return nil, fmt.Errorf("prepare FlareSolverr POST: %w", err)
			}
		}
		cookies := a.requestCookies(spec, vars)
		if method == http.MethodPost && !preflightDone {
			if _, err := requester.Request(ctx, a.tmpl.Site, http.MethodGet, rawURL, "", cookies, settings.Timeout, proxyType, proxyAddress); err != nil {
				return nil, fmt.Errorf("FlareSolverr POST preflight GET %s: %w", rawURL, err)
			}
		}
		postData := ""
		if len(spec.Form) > 0 {
			postData = encodeForm(spec.Form, vars, spec.FormEncoding)
		}
		data, err := requester.Request(ctx, a.tmpl.Site, method, rawURL, postData, cookies, settings.Timeout, proxyType, proxyAddress)
		if err != nil {
			return nil, err
		}
		success := renderMatchRules(spec.Success, vars)
		if !matchSuccess(string(data), success) {
			return nil, fmt.Errorf("success markers were not found in %s", rawURL)
		}
		return data, nil
	}
	if method != http.MethodGet || len(spec.Form) > 0 {
		return nil, errors.New("configured browser backend does not support FlareSolverr form requests")
	}
	if !requestCanUseBrowser(spec, rawURL) {
		return nil, fmt.Errorf("FlareSolverr page fetch supports browser-loadable GET URLs only: method=%q url=%q", spec.Method, rawURL)
	}
	if waiter, ok := a.browser.(BrowserPageWaiter); ok {
		success := renderMatchRules(spec.Success, vars)
		return waiter.FetchPageWait(ctx, a.tmpl.Site, rawURL, settings.Timeout, expectedURLNeedles(rawURL), requiredAllMarkers(success), requiredAnyMarkers(success), strings.TrimSpace(success.Regex))
	}
	return a.browser.FetchPage(ctx, a.tmpl.Site, rawURL)
}

func (a *flareSolverrSiteAccess) requestCookies(spec HTTPRequest, vars map[string]string) map[string]string {
	cookies := make(map[string]string, len(spec.Cookies)+4)
	for _, cookie := range parseCookieHeader(a.cred.Cookie) {
		if cookie != nil && strings.TrimSpace(cookie.Name) != "" {
			cookies[cookie.Name] = cookie.Value
		}
	}
	for k, v := range spec.Cookies {
		if strings.TrimSpace(k) != "" {
			cookies[k] = render(v, vars)
		}
	}
	return cookies
}

func (a *flareSolverrSiteAccess) DownloadTorrent(ctx context.Context, spec HTTPRequest, vars map[string]string, settings Settings) ([]byte, error) {
	if a.browser == nil {
		return nil, errors.New("flaresolverr access mode requires FlareSolverr")
	}
	downloader, ok := a.browser.(BrowserDownloader)
	if !ok {
		return nil, errors.New("flaresolverr access mode requires download support")
	}
	rawURL := render(spec.URL, vars)
	if strings.TrimSpace(rawURL) == "" {
		return nil, errors.New("flaresolverr download URL is empty")
	}
	proxyType, proxyAddress := a.proxy(settings)
	return downloader.Download(ctx, a.tmpl.Site, spec.Method, rawURL, renderedHeaders(spec.Headers, vars), renderedCookieHeader(spec.Cookies, vars), settings.Timeout, proxyType, proxyAddress)
}

func (a *flareSolverrSiteAccess) proxy(settings Settings) (string, string) {
	if settings.ProxyEnabled || a.cred.UseProxy {
		return settings.ProxyType, settings.ProxyAddress
	}
	return "", ""
}

func (a *flareSolverrSiteAccess) SessionCookie() string { return "" }

func cloneClientWithTimeout(client *http.Client, settings Settings) *http.Client {
	if settings.Timeout <= 0 || client.Timeout == settings.Timeout {
		return client
	}
	clone := *client
	clone.Timeout = settings.Timeout
	if clone.Jar == nil {
		jar, _ := cookiejar.New(nil)
		clone.Jar = jar
	}
	return &clone
}

func cloneClientForCredential(client *http.Client, settings Settings, cred Credential) (*http.Client, error) {
	clone := cloneClientWithTimeout(client, settings)
	useProxy := settings.ProxyEnabled || cred.UseProxy
	if !useProxy || strings.TrimSpace(settings.ProxyAddress) == "" {
		return clone, nil
	}
	withProxy := *clone
	transport, err := transportWithProxy(settings)
	if err != nil {
		return nil, err
	}
	withProxy.Transport = transport
	if withProxy.Jar == nil {
		jar, _ := cookiejar.New(nil)
		withProxy.Jar = jar
	}
	return &withProxy, nil
}

func transportWithProxy(settings Settings) (*http.Transport, error) {
	return ProxyTransport(settings.ProxyType, settings.ProxyAddress)
}

// ProxyTransport builds an HTTP transport for the proxy formats supported by
// TorrentMonitor. It is shared by tracker access and notification adapters.
func ProxyTransport(proxyType, proxyAddress string) (*http.Transport, error) {
	proxyType = strings.ToLower(strings.TrimSpace(proxyType))
	proxyAddr := strings.TrimSpace(proxyAddress)
	if proxyAddr == "" {
		return http.DefaultTransport.(*http.Transport).Clone(), nil
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	switch proxyType {
	case "", "http", "https":
		proxyURL, err := parseProxyURL(proxyAddr, "http")
		if err != nil {
			return nil, err
		}
		transport.Proxy = http.ProxyURL(proxyURL)
	case "socks", "socks5":
		addr, err := proxyHostPort(proxyAddr)
		if err != nil {
			return nil, err
		}
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, err
			}
			if err := socks5Connect(ctx, conn, address); err != nil {
				_ = conn.Close()
				return nil, err
			}
			return conn, nil
		}
		transport.Proxy = nil
	default:
		return nil, fmt.Errorf("unsupported proxy type %q", proxyType)
	}
	return transport, nil
}

func parseProxyURL(raw string, defaultScheme string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		raw = defaultScheme + "://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse proxy address: %w", err)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("proxy address %q has no host", raw)
	}
	return u, nil
}

func proxyHostPort(raw string) (string, error) {
	if strings.Contains(raw, "://") {
		u, err := url.Parse(raw)
		if err != nil {
			return "", fmt.Errorf("parse proxy address: %w", err)
		}
		raw = u.Host
	}
	if _, _, err := net.SplitHostPort(raw); err == nil {
		return raw, nil
	}
	return "", fmt.Errorf("proxy address must be host:port, got %q", raw)
}

func socks5Connect(ctx context.Context, conn net.Conn, target string) error {
	deadline, ok := ctx.Deadline()
	if ok {
		_ = conn.SetDeadline(deadline)
	} else {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	}
	defer conn.SetDeadline(time.Time{})

	if _, err := conn.Write([]byte{0x05, 0x01, 0x00}); err != nil {
		return err
	}
	buf := make([]byte, 262)
	if _, err := io.ReadFull(conn, buf[:2]); err != nil {
		return err
	}
	if buf[0] != 0x05 || buf[1] != 0x00 {
		return fmt.Errorf("SOCKS5 proxy rejected no-auth method")
	}
	host, portText, err := net.SplitHostPort(target)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return fmt.Errorf("invalid target port %q", portText)
	}
	req := []byte{0x05, 0x01, 0x00}
	if ip := net.ParseIP(host); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			req = append(req, 0x01)
			req = append(req, v4...)
		} else {
			req = append(req, 0x04)
			req = append(req, ip.To16()...)
		}
	} else {
		if len(host) > 255 {
			return fmt.Errorf("target host is too long for SOCKS5")
		}
		req = append(req, 0x03, byte(len(host)))
		req = append(req, host...)
	}
	req = append(req, byte(port>>8), byte(port))
	if _, err := conn.Write(req); err != nil {
		return err
	}
	if _, err := io.ReadFull(conn, buf[:4]); err != nil {
		return err
	}
	if buf[0] != 0x05 {
		return fmt.Errorf("invalid SOCKS5 response version %d", buf[0])
	}
	if buf[1] != 0x00 {
		return fmt.Errorf("SOCKS5 connect failed with code %d", buf[1])
	}
	var skip int
	switch buf[3] {
	case 0x01:
		skip = 4
	case 0x03:
		if _, err := io.ReadFull(conn, buf[:1]); err != nil {
			return err
		}
		skip = int(buf[0])
	case 0x04:
		skip = 16
	default:
		return fmt.Errorf("invalid SOCKS5 address type %d", buf[3])
	}
	if skip > 0 {
		if _, err := io.ReadFull(conn, buf[:skip]); err != nil {
			return err
		}
	}
	_, err = io.ReadFull(conn, buf[:2])
	return err
}

func matchSuccess(page string, rules MatchRules) bool {
	rules = normalizeMatchRules(rules)
	if needle := strings.TrimSpace(rules.Contains); needle != "" && !strings.Contains(page, needle) {
		return false
	}
	for _, needle := range rules.ContainsAll {
		needle = strings.TrimSpace(needle)
		if needle != "" && !strings.Contains(page, needle) {
			return false
		}
	}
	if len(rules.ContainsAny) > 0 {
		matchedAny := false
		for _, needle := range rules.ContainsAny {
			needle = strings.TrimSpace(needle)
			if needle != "" && strings.Contains(page, needle) {
				matchedAny = true
				break
			}
		}
		if !matchedAny {
			return false
		}
	}
	if strings.TrimSpace(rules.Regex) != "" {
		matched, err := regexp.MatchString(rules.Regex, page)
		return err == nil && matched
	}
	return true
}

func renderMatchRules(rules MatchRules, vars map[string]string) MatchRules {
	rules = normalizeMatchRules(rules)
	out := MatchRules{Contains: render(rules.Contains, vars), Regex: render(rules.Regex, vars)}
	if len(rules.ContainsAll) > 0 {
		out.ContainsAll = make([]string, 0, len(rules.ContainsAll))
		for _, needle := range rules.ContainsAll {
			out.ContainsAll = append(out.ContainsAll, render(needle, vars))
		}
	}
	if len(rules.ContainsAny) > 0 {
		out.ContainsAny = make([]string, 0, len(rules.ContainsAny))
		for _, needle := range rules.ContainsAny {
			out.ContainsAny = append(out.ContainsAny, render(needle, vars))
		}
	}
	return out
}

func requiredAllMarkers(rules MatchRules) []string {
	out := make([]string, 0, len(rules.ContainsAll)+1)
	if needle := strings.TrimSpace(rules.Contains); needle != "" {
		out = append(out, needle)
	}
	for _, needle := range rules.ContainsAll {
		if strings.TrimSpace(needle) != "" {
			out = append(out, strings.TrimSpace(needle))
		}
	}
	return out
}

func requiredAnyMarkers(rules MatchRules) []string {
	out := make([]string, 0, len(rules.ContainsAny))
	for _, needle := range rules.ContainsAny {
		needle = strings.TrimSpace(needle)
		if needle != "" {
			out = append(out, needle)
		}
	}
	return out
}

func expectedURLNeedles(rawURL string) []string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	return []string{rawURL}
}
