package browserbroker

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"torrentmonitor-go/internal/trackerio"
)

const maxPageBytes = 16 << 20

type pageState struct {
	URL       string `json:"url"`
	Title     string `json:"title"`
	Ready     string `json:"ready"`
	HTML      string `json:"html"`
	Challenge bool   `json:"challenge"`
	Login     bool   `json:"login"`
}

func (t *tab) events() {
	for ev := range t.cdp.Events() {
		if ev.Method != "Network.responseReceived" {
			continue
		}
		var p struct {
			Type     string `json:"type"`
			Loader   string `json:"loaderId"`
			Response struct {
				URL     string
				Status  int
				Headers map[string]any
			}
		}
		if json.Unmarshal(ev.Params, &p) != nil || p.Type != "Document" {
			continue
		}
		retry := ""
		for k, v := range p.Response.Headers {
			if strings.EqualFold(k, "retry-after") {
				retry = fmt.Sprint(v)
			}
		}
		t.docMu.Lock()
		if len(t.documents) > 64 {
			t.documents = map[string]documentResponse{}
		}
		t.documents[p.Loader] = documentResponse{URL: p.Response.URL, Status: p.Response.Status, RetryAfter: retry}
		t.docMu.Unlock()
	}
}
func (t *tab) eval(ctx context.Context, expr string, dst any) error {
	raw, err := t.cdp.Call(ctx, "Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true, "awaitPromise": true})
	if err != nil {
		return err
	}
	var res struct {
		Result           struct{ Value json.RawMessage }
		ExceptionDetails json.RawMessage
	}
	if err = json.Unmarshal(raw, &res); err != nil {
		return err
	}
	if len(res.ExceptionDetails) > 0 && string(res.ExceptionDetails) != "null" {
		return errors.New("browser JavaScript evaluation failed")
	}
	if dst == nil {
		return nil
	}
	if len(res.Result.Value) == 0 {
		return errors.New("browser evaluation returned no value")
	}
	return json.Unmarshal(res.Result.Value, dst)
}
func (t *tab) page(ctx context.Context) (pageState, error) {
	var p pageState
	err := t.eval(ctx, `(() => {
  const title=document.title||'', html=document.documentElement?.outerHTML||'';
  const low=title.toLowerCase().trim();
  const challenge=['just a moment...', 'just a moment…','один момент...','один момент…','ddos-guard'].includes(low) ||
    !!document.querySelector('#challenge-form,#challenge-error-text,#cf-challenge-running') ||
    (html.includes('/cdn-cgi/challenge-platform/') && !!document.querySelector('meta[name="robots"][content="noindex,nofollow"]'));
  return {url:location.href,title,ready:document.readyState,html:html.slice(0,16777216),challenge,
    login:!!document.querySelector('input[type=password]') && !!document.querySelector('form')};
 })()`, &p)
	if err == nil {
		t.setPage(p.URL, p.Title)
	}
	return p, err
}
func validPageURL(raw string) (*url.URL, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return nil, errors.New("only HTTP(S) tracker URLs are supported")
	}
	return u, nil
}
func sameOrigin(a, b string) bool {
	u, e := validPageURL(a)
	v, f := validPageURL(b)
	return e == nil && f == nil && strings.EqualFold(u.Scheme, v.Scheme) && strings.EqualFold(u.Host, v.Host)
}
func (t *tab) navigate(ctx context.Context, raw string) (string, error) {
	if _, err := validPageURL(raw); err != nil {
		return "", err
	}
	t.docMu.Lock()
	t.documents = map[string]documentResponse{}
	t.docMu.Unlock()
	r, err := t.cdp.Call(ctx, "Page.navigate", map[string]any{"url": raw})
	if err != nil {
		return "", err
	}
	var n struct {
		Loader    string `json:"loaderId"`
		ErrorText string `json:"errorText"`
	}
	if err = json.Unmarshal(r, &n); err != nil {
		return "", err
	}
	if n.ErrorText != "" {
		return "", fmt.Errorf("Chromium navigation: %s", n.ErrorText)
	}
	return n.Loader, nil
}
func (t *tab) loader(ctx context.Context) string {
	r, e := t.cdp.Call(ctx, "Page.getFrameTree", nil)
	if e != nil {
		return ""
	}
	var x struct {
		FrameTree struct {
			Frame struct {
				Loader string `json:"loaderId"`
			}
		}
	}
	if json.Unmarshal(r, &x) != nil {
		return ""
	}
	return x.FrameTree.Frame.Loader
}
func (t *tab) statusError(loader string) error {
	t.docMu.Lock()
	d := t.documents[loader]
	t.docMu.Unlock()
	if d.Status >= 400 {
		return &trackerio.StatusError{URL: d.URL, Status: d.Status, Retry: trackerio.RetryAfter(d.Status, d.RetryAfter)}
	}
	return nil
}
func (t *tab) setCookies(ctx context.Context, raw string, cookies map[string]string) error {
	if _, err := validPageURL(raw); err != nil {
		return err
	}
	for k, v := range cookies {
		if strings.TrimSpace(k) == "" {
			continue
		}
		result, err := t.cdp.Call(ctx, "Network.setCookie", map[string]any{"url": raw, "name": k, "value": v})
		if err != nil {
			return err
		}
		var r struct{ Success bool }
		if err = json.Unmarshal(result, &r); err != nil || !r.Success {
			return errors.New("Chromium rejected a template cookie")
		}
	}
	return nil
}

func (m *Manager) acquire(ctx context.Context, tracker string) (func(time.Duration), error) {
	return trackerio.ScopeFrom(ctx, &m.limits, strings.ToLower(strings.TrimSpace(tracker)), trackerio.DefaultDelay).Acquire(ctx)
}
func operationTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	return context.WithTimeout(ctx, timeout)
}
func (m *Manager) FetchPage(ctx context.Context, tracker, raw string) ([]byte, error) {
	return m.Request(ctx, tracker, http.MethodGet, raw, "", nil, 30*time.Second, "", "")
}
func (m *Manager) Request(ctx context.Context, tracker, method, raw, postData string, cookies map[string]string, timeout time.Duration, kind, address string) (data []byte, err error) {
	release, e := m.acquire(ctx, tracker)
	if e != nil {
		return nil, e
	}
	defer func() { release(retryDuration(err)) }()
	ctx, cancel := operationTimeout(ctx, timeout)
	defer cancel()
	t, e := m.getTab(ctx, tracker, kind, address)
	if e != nil {
		return nil, e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status == "needs_interaction" {
		return nil, t.interaction("tracker browser is awaiting manual interaction")
	}
	t.setState("busy")
	defer func() {
		if t.snapshot().Status == "busy" {
			if err != nil {
				t.stopLoading(err)
			}
			t.setState("idle")
		}
	}()
	if e = t.setCookies(ctx, raw, cookies); e != nil {
		return nil, e
	}
	switch strings.ToUpper(method) {
	case "", http.MethodGet:
		loader, e := t.navigate(ctx, raw)
		if e != nil {
			return nil, e
		}
		p, e := t.waitPage(ctx, raw, loader, false)
		if e != nil {
			return nil, e
		}
		return []byte(p.HTML), nil
	case http.MethodPost:
		data, e := t.fetch(ctx, method, raw, postData, map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, false)
		if e != nil {
			return nil, e
		}
		return data, nil
	default:
		return nil, errors.New("unsupported browser request method")
	}
}
func retryDuration(err error) time.Duration {
	var status *trackerio.StatusError
	if errors.As(err, &status) {
		return status.Retry
	}
	return 0
}

func (t *tab) waitPage(ctx context.Context, raw, loader string, wantToken bool) (pageState, error) {
	// Poll the browser state, not the tracker: this does not navigate or send a refresh.
	start := time.Now()
	var sawChallenge bool
	var clicked bool
	var clickedAt time.Time
	timer := time.NewTicker(400 * time.Millisecond)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			if sawChallenge {
				return pageState{}, t.interaction("browser security check did not complete; open the browser to continue")
			}
			return pageState{}, ctx.Err()
		case <-timer.C:
		}
		actual := t.loader(ctx)
		if loader != "" && actual == "" {
			continue
		}
		p, err := t.page(ctx)
		if err != nil {
			continue
		}
		if p.URL == "about:blank" || !sameOrigin(p.URL, raw) {
			continue
		}
		if p.Ready != "complete" && p.Ready != "interactive" {
			continue
		}
		// The target may be the previous document while Page.navigate is in flight.
		// Wait for the expected loader or a subsequent redirect before accepting it.
		if loader != "" && actual != loader && !sawChallenge {
			continue
		}
		if wantToken {
			token, e := t.turnstileToken(ctx)
			if e == nil && token != "" {
				return p, nil
			}
		}
		if p.Challenge || wantToken {
			sawChallenge = true
			if !clicked {
				ok, _ := t.trySimpleCheckbox(ctx)
				if ok {
					clicked = true
					clickedAt = time.Now()
					continue
				}
			}
			if (clicked && time.Since(clickedAt) > 12*time.Second) || time.Since(start) > 20*time.Second {
				return pageState{}, t.interaction("security verification requires manual interaction")
			}
			continue
		}
		if time.Since(start) < time.Second {
			continue
		}
		if e := t.statusError(actual); e != nil {
			return pageState{}, e
		}
		if p.HTML != "" {
			return p, nil
		}
	}
}

func (m *Manager) SolveTurnstile(ctx context.Context, tracker, raw string, cookies map[string]string, _ int, timeout time.Duration, kind, address string) (token string, err error) {
	release, e := m.acquire(ctx, tracker)
	if e != nil {
		return "", e
	}
	defer func() { release(retryDuration(err)) }()
	ctx, cancel := operationTimeout(ctx, timeout)
	defer cancel()
	t, e := m.getTab(ctx, tracker, kind, address)
	if e != nil {
		return "", e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status == "needs_interaction" {
		return "", t.interaction("tracker browser is awaiting manual interaction")
	}
	t.setState("busy")
	defer func() {
		if t.snapshot().Status == "busy" {
			if err != nil {
				t.stopLoading(err)
			}
			t.setState("idle")
		}
	}()
	if e = t.setCookies(ctx, raw, cookies); e != nil {
		return "", e
	}
	loader, e := t.navigate(ctx, raw)
	if e != nil {
		return "", e
	}
	if _, e = t.waitPage(ctx, raw, loader, true); e != nil {
		return "", e
	}
	return t.turnstileToken(ctx)
}
func (t *tab) turnstileToken(ctx context.Context) (string, error) {
	var token string
	err := t.eval(ctx, `document.querySelector('input[name="cf-turnstile-response"]')?.value || ''`, &token)
	return token, err
}

func (m *Manager) Download(ctx context.Context, tracker, method, raw string, headers map[string]string, cookieHeader string, timeout time.Duration, kind, address string) (data []byte, err error) {
	release, e := m.acquire(ctx, tracker)
	if e != nil {
		return nil, e
	}
	defer func() { release(retryDuration(err)) }()
	ctx, cancel := operationTimeout(ctx, timeout)
	defer cancel()
	t, e := m.getTab(ctx, tracker, kind, address)
	if e != nil {
		return nil, e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status == "needs_interaction" {
		return nil, t.interaction("tracker browser is awaiting manual interaction")
	}
	t.setState("busy")
	defer func() {
		if t.snapshot().Status == "busy" {
			if err != nil {
				t.stopLoading(err)
			}
			t.setState("idle")
		}
	}()
	r := &http.Request{Header: http.Header{"Cookie": []string{cookieHeader}}}
	cookies := map[string]string{}
	for _, cookie := range r.Cookies() {
		cookies[cookie.Name] = cookie.Value
	}
	if e = t.setCookies(ctx, raw, cookies); e != nil {
		return nil, e
	}
	if method == "" {
		method = http.MethodGet
	}
	return t.fetch(ctx, method, raw, "", headers, true)
}
func (t *tab) fetch(ctx context.Context, method, raw, body string, headers map[string]string, binary bool) ([]byte, error) {
	if _, e := validPageURL(raw); e != nil {
		return nil, e
	}
	var current string
	if e := t.eval(ctx, "location.href", &current); e != nil {
		return nil, e
	}
	if !sameOrigin(current, raw) {
		return nil, errors.New("browser request must stay on the tracker origin")
	}
	method = strings.ToUpper(method)
	if method != http.MethodGet && method != http.MethodPost {
		return nil, errors.New("unsupported browser fetch method")
	}
	// Only same-origin requests. Chromium sets the identity and Cookie itself.
	allowed := map[string]string{}
	referrer := ""
	for k, v := range headers {
		switch strings.ToLower(k) {
		case "referer":
			if sameOrigin(raw, v) {
				referrer = v
			}
		case "accept", "accept-language", "content-type", "x-requested-with":
			allowed[k] = v
		}
	}
	params, _ := json.Marshal(map[string]any{"url": raw, "method": method, "body": body, "headers": allowed, "referrer": referrer, "binary": binary, "limit": maxPageBytes})
	expr := `(async(p)=>{
   const opt={method:p.method, headers:p.headers, credentials:'same-origin', mode:'same-origin', redirect:'follow'};
   if(p.referrer)opt.referrer=p.referrer;
   if(p.method==='POST')opt.body=p.body;
   const r=await fetch(p.url,opt);
   if(new URL(r.url).origin!==location.origin)throw Error('cross origin redirect');
   const reader=r.body?.getReader(), parts=[];let total=0;
   if(reader)for(;;){const {done,value}=await reader.read();if(done)break;total+=value.length;
     if(total>p.limit){await reader.cancel();throw Error('response too large')}parts.push(value)}
   const bytes=new Uint8Array(total);let offset=0;for(const part of parts){bytes.set(part,offset);offset+=part.length}
   let data='';
   if(p.binary){for(let i=0;i<bytes.length;i+=0x4000)data+=String.fromCharCode(...bytes.subarray(i,i+0x4000));data=btoa(data)}
   else {const charset=(r.headers.get('content-type')||'').match(/charset\s*=\s*([^;\s]+)/i)?.[1]?.replace(/["']/g,'')||document.characterSet||'utf-8';try{data=new TextDecoder(charset).decode(bytes)}catch{data=new TextDecoder().decode(bytes)}}
   return {status:r.status,url:r.url,retry:r.headers.get('retry-after')||'',data};
 })(` + string(params) + `)\n`
	var response struct {
		Status           int
		URL, Retry, Data string
	}
	if e := t.eval(ctx, expr, &response); e != nil {
		return nil, e
	}
	if response.Status >= 400 {
		return nil, &trackerio.StatusError{URL: response.URL, Status: response.Status, Retry: trackerio.RetryAfter(response.Status, response.Retry)}
	}
	if binary {
		return base64.StdEncoding.DecodeString(response.Data)
	}
	return []byte(response.Data), nil
}

// ManualOpen pauses just this tracker. It is called by the service's tracker queue.
func (m *Manager) ManualOpen(ctx context.Context, tracker, raw, kind, address string) (SessionInfo, error) {
	release, e := m.acquire(ctx, tracker)
	if e != nil {
		return SessionInfo{}, e
	}
	defer release(0)
	ctx, cancel := operationTimeout(ctx, 30*time.Second)
	defer cancel()
	t, e := m.getTab(ctx, tracker, kind, address)
	if e != nil {
		return SessionInfo{}, e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status != "needs_interaction" {
		t.setState("needs_interaction")
		if _, e = t.navigate(ctx, raw); e != nil {
			return t.snapshot(), e
		}
		t.setPage(raw, "")
	}
	return t.snapshot(), nil
}
func (m *Manager) Pause(ctx context.Context, id string) (SessionInfo, error) {
	t, e := m.find(id)
	if e != nil {
		return SessionInfo{}, e
	}
	// No unbounded wait from the viewer while an automated operation is running.
	if !t.op.TryLock() {
		return SessionInfo{}, errors.New("tracker request is running; retry when it finishes")
	}
	defer t.op.Unlock()
	t.setState("needs_interaction")
	return t.snapshot(), nil
}
func (m *Manager) Done(ctx context.Context, id string) (SessionInfo, error) {
	t, e := m.find(id)
	if e != nil {
		return SessionInfo{}, e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Manual {
		return t.snapshot(), errors.New("extra manual tabs have no automatic monitor; close the tab instead")
	}
	p, e := t.page(ctx)
	if e != nil {
		return t.snapshot(), e
	}
	if p.Challenge || p.Ready == "loading" {
		return t.snapshot(), errors.New("browser still shows a security check or is loading")
	}
	t.setState("idle")
	return t.snapshot(), nil
}
func (m *Manager) Frame(ctx context.Context, id string) ([]byte, error) {
	t, e := m.find(id)
	if e != nil {
		return nil, e
	}
	if !t.op.TryLock() {
		return nil, errors.New("tracker request is running")
	}
	defer t.op.Unlock()
	if t.snapshot().Status != "needs_interaction" {
		return nil, errors.New("pause tracker before opening its viewer")
	}
	raw, e := t.cdp.Call(ctx, "Page.captureScreenshot", map[string]any{"format": "jpeg", "quality": 75, "captureBeyondViewport": false})
	if e != nil {
		return nil, e
	}
	var v struct{ Data string }
	if e = json.Unmarshal(raw, &v); e != nil {
		return nil, e
	}
	_, _ = t.page(ctx)
	return base64.StdEncoding.DecodeString(v.Data)
}

type InputEvent struct {
	Kind                  string  `json:"kind"`
	Type                  string  `json:"type"`
	X                     float64 `json:"x"`
	Y                     float64 `json:"y"`
	DeltaX                float64 `json:"delta_x"`
	DeltaY                float64 `json:"delta_y"`
	Button                string  `json:"button"`
	ClickCount            int     `json:"click_count"`
	Modifiers             int     `json:"modifiers"`
	Key                   string  `json:"key"`
	Code                  string  `json:"code"`
	Text                  string  `json:"text"`
	WindowsVirtualKeyCode int     `json:"windows_virtual_key_code"`
}

func (m *Manager) Input(ctx context.Context, id string, ev InputEvent) error {
	t, e := m.find(id)
	if e != nil {
		return e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status != "needs_interaction" {
		return errors.New("tracker is not paused for manual input")
	}
	var method string
	var p map[string]any
	switch ev.Kind {
	case "mouse":
		switch ev.Type {
		case "mousePressed", "mouseReleased", "mouseWheel", "mouseMoved":
		default:
			return errors.New("unsupported mouse input")
		}
		method = "Input.dispatchMouseEvent"
		p = map[string]any{"type": ev.Type, "x": ev.X, "y": ev.Y, "modifiers": ev.Modifiers}
		if ev.Type == "mouseWheel" {
			p["deltaX"] = ev.DeltaX
			p["deltaY"] = ev.DeltaY
		} else if ev.Type != "mouseMoved" {
			p["button"] = ev.Button
			p["clickCount"] = ev.ClickCount
		}
	case "keyboard":
		switch ev.Type {
		case "insertText":
			method = "Input.insertText"
			p = map[string]any{"text": ev.Text}
		case "rawKeyDown", "keyDown", "keyUp", "char":
			method = "Input.dispatchKeyEvent"
			p = map[string]any{"type": ev.Type, "key": ev.Key, "code": ev.Code, "text": ev.Text, "modifiers": ev.Modifiers, "windowsVirtualKeyCode": ev.WindowsVirtualKeyCode}
		default:
			return errors.New("unsupported keyboard input")
		}
	default:
		return errors.New("unsupported input")
	}
	_, e = t.cdp.Call(ctx, method, p)
	return e
}

func (m *Manager) Navigate(ctx context.Context, id, raw string) error {
	t, e := m.find(id)
	if e != nil {
		return e
	}
	t.op.Lock()
	defer t.op.Unlock()
	if t.snapshot().Status != "needs_interaction" {
		return errors.New("tracker is not paused for manual input")
	}
	// The authenticated manual viewer can visit another HTTP(S) site using
	// the same profile and tab. Automated requests retain their origin checks.
	raw = strings.TrimSpace(raw)
	if _, e = t.navigate(ctx, raw); e != nil {
		return e
	}
	t.setPage(raw, "")
	return nil
}

func (t *tab) stopLoading(operationErr error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Stopping a document and its outstanding resource requests prevents the
	// next queued job from overlapping a failed navigation.
	var status *trackerio.StatusError
	if _, err := t.cdp.Call(ctx, "Page.stopLoading", nil); err != nil || !errors.As(operationErr, &status) {
		_ = devtools(ctx, t.p.endpoint, http.MethodGet, "/json/close/"+url.PathEscape(t.target), nil)
		_ = t.cdp.Close()
	}
}
