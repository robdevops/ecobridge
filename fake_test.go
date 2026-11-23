package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// testToken is the fake services' bearer token.
const testToken = "s3cret-token-xyz"

// fakeEco is ecobot-mcp (or irrigation-mcp) as EcoBridge reaches it:
// Streamable HTTP at /mcp behind a bearer token, with sessions, answering
// in JSON or, with sse, as an event stream with a notification first. It
// keeps every tool call it was asked.
type fakeEco struct {
	t  *testing.T
	ts *httptest.Server

	mu       sync.Mutex
	sse      bool
	sessions map[string]bool
	n        int
	calls    []fakeCall
	reads    []string
	report   string        // ecobot://status's report
	noPic    bool          // ecobot://status without its picture
	sources  []string      // ecobot://station's
	alerts   []event       // the alert log, oldest first
	identity string        // the log's
	slow     time.Duration // each tool call waits this long
	down     bool          // every request answered 503
	charts   int           // the charts summary draws, if more than one
}

// fakeCall is a tools/call as the fake got it.
type fakeCall struct {
	Name string
	Args map[string]any
	Meta map[string]any
}

func newFake(t *testing.T) *fakeEco {
	f := &fakeEco{t: t, sessions: map[string]bool{}, report: "Outdoor 21.5 °C, humidity 60%", identity: "log-a",
		sources: []string{"AirGradient", "Ecowitt", "Forecast", "Pollen"}}
	f.ts = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.ts.Close)
	return f
}

// url is the fake's MCP URL, as ECO_MCP_URL gives it.
func (f *fakeEco) url() string { return f.ts.URL + "/mcp?charts=png" }

// forget drops every session, as a restart of the service does.
func (f *fakeEco) forget() {
	f.mu.Lock()
	f.sessions = map[string]bool{}
	f.mu.Unlock()
}

// set changes the fake under its lock.
func (f *fakeEco) set(fn func(f *fakeEco)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// called is the tool calls so far.
func (f *fakeEco) called() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

// addAlert appends an alert to the log.
func (f *fakeEco) addAlert(e event) {
	f.mu.Lock()
	defer f.mu.Unlock()
	e.ID = int64(len(f.alerts) + 1)
	if f.alerts != nil && len(f.alerts) > 0 {
		e.ID = f.alerts[len(f.alerts)-1].ID + 1
	}
	if e.Time == "" {
		e.Time = time.Now().Format(time.RFC3339)
	}
	f.alerts = append(f.alerts, e)
}

// fakePNG is the picture the fake draws for a chart.
func fakePNG(what string) []byte { return []byte("\x89PNG fake " + what) }

func (f *fakeEco) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/mcp" {
		http.Error(w, "no", http.StatusNotFound)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+testToken {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !strings.Contains(r.Header.Get("Accept"), "application/json") {
		http.Error(w, "accept", http.StatusNotAcceptable)
		return
	}
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.NewDecoder(r.Body).Decode(&m) != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	down := f.down
	f.mu.Unlock()
	if down {
		http.Error(w, "down", http.StatusServiceUnavailable)
		return
	}
	if m.Method == "initialize" {
		f.mu.Lock()
		f.n++
		id := "sess-" + strconv.Itoa(f.n)
		f.sessions[id] = true
		f.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", id)
		f.answer(w, m.ID, map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]string{"name": "ecobot-mcp"}}, nil)
		return
	}
	f.mu.Lock()
	known := f.sessions[r.Header.Get("Mcp-Session-Id")]
	f.mu.Unlock()
	if !known {
		http.Error(w, "session", http.StatusNotFound)
		return
	}
	if r.Header.Get("Mcp-Protocol-Version") != "2025-06-18" {
		http.Error(w, "version", http.StatusBadRequest)
		return
	}
	if len(m.ID) == 0 { // a notification
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch m.Method {
	case "tools/call":
		var p struct {
			Name      string         `json:"name"`
			Arguments map[string]any `json:"arguments"`
			Meta      map[string]any `json:"_meta"`
		}
		json.Unmarshal(m.Params, &p)
		f.mu.Lock()
		f.calls = append(f.calls, fakeCall{p.Name, p.Arguments, p.Meta})
		slow := f.slow
		f.mu.Unlock()
		if slow > 0 {
			select {
			case <-time.After(slow):
			case <-r.Context().Done():
				return
			}
		}
		f.answer(w, m.ID, f.tool(p.Name, p.Arguments), nil)
	case "resources/read":
		var p uriParams
		json.Unmarshal(m.Params, &p)
		f.mu.Lock()
		f.reads = append(f.reads, p.URI)
		f.mu.Unlock()
		res, ok := f.resource(p.URI)
		if !ok {
			f.answer(w, m.ID, nil, &rpcError{-32002, "No resource " + p.URI})
			return
		}
		f.answer(w, m.ID, res, nil)
	default:
		f.answer(w, m.ID, nil, &rpcError{-32601, "method not found"})
	}
}

// answer writes the JSON-RPC answer, in JSON or as an event stream.
func (f *fakeEco) answer(w http.ResponseWriter, id json.RawMessage, result any, rerr *rpcError) {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	data, _ := json.Marshal(msg)
	f.mu.Lock()
	sse := f.sse
	f.mu.Unlock()
	if !sse {
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprintf(w, ": a comment\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{\"level\":\"info\"}}\n\n")
	fmt.Fprintf(w, "event: message\nid: 1\ndata: %s\n\n", data)
}

// tool answers summary as ecobot-mcp does with ?charts=png: the charts'
// titles in the text, a PNG each, and the full charts in _meta.
func (f *fakeEco) tool(name string, args map[string]any) map[string]any {
	if name != "summary" {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": `{"error":"No tool ` + name + `."}`}}, "isError": true}
	}
	var readings []string
	if rs, ok := args["readings"].([]any); ok {
		for _, r := range rs {
			readings = append(readings, fmt.Sprint(r))
		}
	}
	what := strings.Join(readings, "+")
	if what == "nothing" {
		return map[string]any{"content": []map[string]any{{"type": "text", "text": `{"error":"There are no nothing readings."}`}}, "isError": true}
	}
	period := fmt.Sprint(args["period"])
	title := what + " over " + period
	ps := []map[string]string{{"period": "1d", "label": "1D"}, {"period": "7d", "label": "7D"}, {"period": "1m", "label": "1M"}, {"period": "3m", "label": "3M"}, {"period": "1y", "label": "1Y"}}
	f.mu.Lock()
	n := max(f.charts, 1)
	f.mu.Unlock()
	var full []map[string]any
	var brief []map[string]string
	content := []map[string]any{{}}
	for i := range n {
		t, pic := title, what+" "+period
		if i > 0 {
			t, pic = fmt.Sprintf("%s #%d", title, i+1), fmt.Sprintf("%s #%d", pic, i+1)
		}
		full = append(full, map[string]any{"title": t, "period": period, "panels": []any{}, "drawn_by": map[string]any{"tool": "summary", "arguments": args, "periods": ps}})
		brief = append(brief, map[string]string{"title": t, "period": period})
		content = append(content, map[string]any{"type": "image", "mimeType": "image/png", "data": base64.StdEncoding.EncodeToString(fakePNG(pic))})
	}
	text, _ := json.Marshal(map[string]any{"charts": brief, "chart_note": "The chart is the image attached.", "caption": fakeCaption(what, period)})
	content[0] = map[string]any{"type": "text", "text": string(text)}
	return map[string]any{"content": content, "_meta": map[string]any{metaCharts: full, "ecobot/chart_dark": false}}
}

// resource answers resources/read.
func (f *fakeEco) resource(uri string) (any, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	text := func(v any) map[string]any {
		data, _ := json.Marshal(v)
		return map[string]any{"uri": uri, "mimeType": "application/json", "text": string(data)}
	}
	u, _ := url.Parse(uri)
	switch base := u.Scheme + "://" + u.Host + u.Path; base {
	case statusURI:
		contents := []any{text(map[string]any{"report": f.report, "gauges": []any{}})}
		if !f.noPic {
			contents = append(contents, map[string]any{"uri": uri, "mimeType": "image/png", "blob": base64.StdEncoding.EncodeToString(fakePNG("gauges " + f.report))})
		}
		return map[string]any{"contents": contents}, true
	case stationURI:
		src := map[string]any{}
		for _, s := range f.sources {
			src[s] = map[string]string{"mode": "x"}
		}
		return map[string]any{"contents": []any{text(map[string]any{"name": "Home", "sources": src})}}, true
	case alertsURI, irrigationURI:
		since, _ := strconv.ParseInt(u.Query().Get("since"), 10, 64)
		var out []event
		var last int64
		for _, e := range f.alerts {
			last = e.ID
			if e.ID > since {
				out = append(out, e)
			}
		}
		if out == nil {
			out = []event{}
		}
		return map[string]any{"contents": []any{text(map[string]any{"alerts": out, "last_id": last, "identity": f.identity})}}, true
	}
	return nil, false
}

// fakeCaption is the caption the fake's summary gives with its chart.
func fakeCaption(what, period string) string {
	return "Past " + period + ":\n" + what + " high 9, low 1"
}
