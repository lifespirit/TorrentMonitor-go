package browserbroker

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// A checkbox is a candidate only inside a verified Turnstile frame. Arbitrary
// page inputs and more complicated challenges are never clicked.
type domNode struct {
	NodeName        string
	BackendNodeID   int64
	FrameID         string
	Attributes      []string
	Children        []domNode
	ShadowRoots     []domNode
	ContentDocument *domNode
}

func (n domNode) attr(key string) string {
	for i := 0; i+1 < len(n.Attributes); i += 2 {
		if n.Attributes[i] == key {
			return n.Attributes[i+1]
		}
	}
	return ""
}
func (n domNode) hasAttr(key string) bool {
	for i := 0; i+1 < len(n.Attributes); i += 2 {
		if n.Attributes[i] == key {
			return true
		}
	}
	return false
}
func walkDOM(n domNode, visit func(domNode)) {
	visit(n)
	for _, x := range n.Children {
		walkDOM(x, visit)
	}
	for _, x := range n.ShadowRoots {
		walkDOM(x, visit)
	}
	if n.ContentDocument != nil {
		walkDOM(*n.ContentDocument, visit)
	}
}
func trustedWidget(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && strings.EqualFold(u.Hostname(), "challenges.cloudflare.com") && u.User == nil
}
func widgets(n domNode) []domNode {
	out := []domNode{}
	walkDOM(n, func(v domNode) {
		if strings.EqualFold(v.NodeName, "IFRAME") && trustedWidget(v.attr("src")) {
			out = append(out, v)
		}
	})
	return out
}
func simpleCheckbox(n domNode) (domNode, bool) {
	var out []domNode
	walkDOM(n, func(v domNode) {
		if strings.EqualFold(v.NodeName, "INPUT") && strings.EqualFold(v.attr("type"), "checkbox") && !v.hasAttr("disabled") && !v.hasAttr("hidden") && !v.hasAttr("checked") && v.attr("aria-hidden") != "true" && v.attr("aria-disabled") != "true" && v.attr("aria-checked") != "true" {
			out = append(out, v)
		}
	})
	if len(out) == 1 && out[0].BackendNodeID != 0 {
		return out[0], true
	}
	return domNode{}, false
}

type domCall func(context.Context, string, any) (json.RawMessage, error)

func rootDOM(ctx context.Context, call domCall) (domNode, error) {
	raw, e := call(ctx, "DOM.getDocument", map[string]any{"depth": -1, "pierce": true})
	if e != nil {
		return domNode{}, e
	}
	var d struct{ Root domNode }
	e = json.Unmarshal(raw, &d)
	return d.Root, e
}
func nodeBox(ctx context.Context, call domCall, n domNode) ([]float64, error) {
	raw, e := call(ctx, "DOM.getBoxModel", map[string]any{"backendNodeId": n.BackendNodeID})
	if e != nil {
		return nil, e
	}
	var d struct{ Model struct{ Content []float64 } }
	e = json.Unmarshal(raw, &d)
	return d.Model.Content, e
}
func checkboxCenter(box []float64) (x, y float64, ok bool) {
	if len(box) != 8 {
		return 0, 0, false
	}
	for _, f := range box {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, 0, false
		}
	}
	w := math.Hypot(box[2]-box[0], box[3]-box[1])
	h := math.Hypot(box[6]-box[0], box[7]-box[1])
	// Exclude invisible inputs, broad labels, and ambiguous puzzle elements.
	if w < 10 || h < 10 || w > 60 || h > 60 {
		return 0, 0, false
	}
	return (box[0] + box[4]) / 2, (box[1] + box[5]) / 2, true
}

// trySimpleCheckbox returns attempted=true once an actual press was dispatched,
// even if a subsequent command fails. The caller never loops presses.
func (t *tab) trySimpleCheckbox(parent context.Context) (attempted bool, err error) {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	root, e := rootDOM(ctx, t.cdp.Call)
	if e != nil {
		return false, e
	}
	frames := widgets(root)
	if len(frames) != 1 {
		return false, nil
	}
	f := frames[0]
	if _, e = t.cdp.Call(ctx, "DOM.scrollIntoViewIfNeeded", map[string]any{"backendNodeId": f.BackendNodeID}); e != nil {
		return false, e
	}
	call := domCall(t.cdp.Call)
	var doc domNode
	var offsetX, offsetY float64
	if f.ContentDocument != nil {
		doc = *f.ContentDocument
	} else {
		// Cross-process frames expose a separate DevTools target. Only inspect the
		// target matching the exact frame ID and the already validated widget host.
		var targets []struct {
			ID, URL, Type string
			WebSocket     string `json:"webSocketDebuggerUrl"`
		}
		if e = devtools(ctx, t.p.endpoint, http.MethodGet, "/json/list", &targets); e != nil {
			return false, e
		}
		ws := ""
		for _, target := range targets {
			if target.ID == f.FrameID && target.Type == "iframe" && trustedWidget(target.URL) {
				ws = target.WebSocket
				break
			}
		}
		if ws == "" {
			return false, nil
		}
		c, e := newCDP(ctx, ws)
		if e != nil {
			return false, e
		}
		defer c.Close()
		call = c.Call
		doc, e = rootDOM(ctx, call)
		if e != nil {
			return false, e
		}
		b, e := nodeBox(ctx, t.cdp.Call, f)
		if e != nil || len(b) != 8 {
			return false, e
		}
		offsetX = b[0]
		offsetY = b[1]
	}
	check, ok := simpleCheckbox(doc)
	if !ok {
		return false, nil
	}
	box, e := nodeBox(ctx, call, check)
	if e != nil {
		return false, e
	}
	x, y, ok := checkboxCenter(box)
	if !ok {
		return false, nil
	}
	x += offsetX
	y += offsetY
	var viewport struct{ W, H float64 }
	if e = t.eval(ctx, "({w:innerWidth,h:innerHeight})", &viewport); e != nil {
		return false, e
	}
	if x < 0 || y < 0 || x >= viewport.W || y >= viewport.H {
		return false, nil
	}
	params := map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "clickCount": 1}
	if _, e = t.cdp.Call(ctx, "Input.dispatchMouseEvent", params); e != nil {
		return true, e
	}
	params["type"] = "mouseReleased"
	_, e = t.cdp.Call(ctx, "Input.dispatchMouseEvent", params)
	t.p.logger.Info("simple verification checkbox interaction attempted", "tracker", t.tracker, "completed", e == nil)
	return true, e
}
