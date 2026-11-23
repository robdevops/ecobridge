package ecomcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// server is a Streamable HTTP MCP server for the tests: it answers
// initialize with a session, then each request with answer, as JSON or
// (sse) an event stream.
type server struct {
	mu       sync.Mutex
	sse      bool
	sessions int
	known    map[string]bool
	headers  []http.Header
	answer   func(method string, params json.RawMessage) (any, *RPCError)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	json.NewDecoder(r.Body).Decode(&m)
	s.mu.Lock()
	s.headers = append(s.headers, r.Header.Clone())
	if m.Method == "initialize" {
		s.sessions++
		id := fmt.Sprintf("s%d", s.sessions)
		s.known[id] = true
		w.Header().Set("Mcp-Session-Id", id)
	} else if !s.known[r.Header.Get("Mcp-Session-Id")] {
		s.mu.Unlock()
		http.Error(w, "unknown session", http.StatusNotFound)
		return
	}
	sse := s.sse
	s.mu.Unlock()
	if len(m.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	var rerr *RPCError
	if m.Method == "initialize" {
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{}, "serverInfo": map[string]string{"name": "t"}}
	} else {
		result, rerr = s.answer(m.Method, m.Params)
	}
	msg := map[string]any{"jsonrpc": "2.0", "id": m.ID}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	data, _ := json.Marshal(msg)
	if !sse {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Write(data)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	// A ping of the server's, an answer to another request, then the
	// answer split over two data lines.
	io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":\"p1\",\"method\":\"ping\"}\n\n")
	io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":99999,\"result\":{}}\n\n")
	text := string(data)
	half := strings.Index(text, ",")
	fmt.Fprintf(w, "event: message\ndata: %s\ndata: %s\n\n", text[:half+1], text[half+1:])
}

func newServer(t *testing.T) (*server, *Client) {
	s := &server{known: map[string]bool{}, answer: func(method string, params json.RawMessage) (any, *RPCError) {
		switch method {
		case "tools/call":
			var p struct {
				Name string         `json:"name"`
				Meta map[string]any `json:"_meta"`
			}
			json.Unmarshal(params, &p)
			return map[string]any{"content": []map[string]string{{"type": "text", "text": p.Name + " " + fmt.Sprint(p.Meta["k"])}}, "_meta": map[string]any{"x": 1}}, nil
		case "resources/read":
			return map[string]any{"contents": []map[string]string{{"uri": "u", "text": "t"}, {"uri": "u", "mimeType": "image/png", "blob": "AA=="}}}, nil
		}
		return nil, &RPCError{-32601, "no " + method}
	}}
	ts := httptest.NewServer(s)
	t.Cleanup(ts.Close)
	return s, New("svc", ts.URL+"/mcp", "tok", ts.Client())
}

// A tool call and a resource read, answered as JSON and as an event
// stream, in one session, with the token, the session and the revision.
func TestClient(t *testing.T) {
	for _, sse := range []bool{false, true} {
		s, c := newServer(t)
		s.sse = sse
		r, err := c.CallTool(context.Background(), "summary", map[string]any{"a": 1}, map[string]any{"k": "v"})
		if err != nil || len(r.Content) != 1 || r.Content[0].Text != "summary v" || string(r.Meta["x"]) != "1" {
			t.Fatalf("sse %v: %+v, %v", sse, r, err)
		}
		res, err := c.ReadResource(context.Background(), "ecobot://status")
		if err != nil || len(res) != 2 || res[0].Text != "t" || res[1].Blob != "AA==" {
			t.Fatalf("sse %v: %+v, %v", sse, res, err)
		}
		if s.sessions != 1 || len(s.headers) != 4 {
			t.Fatalf("sse %v: %d sessions, %d requests", sse, s.sessions, len(s.headers))
		}
		for i, h := range s.headers {
			if h.Get("Authorization") != "Bearer tok" || !strings.Contains(h.Get("Accept"), "text/event-stream") {
				t.Errorf("request %d: %v", i, h)
			}
			if i > 0 && (h.Get("Mcp-Session-Id") != "s1" || h.Get("Mcp-Protocol-Version") != "2025-06-18") {
				t.Errorf("request %d: %v", i, h)
			}
		}
	}
}

// A session the server forgot is made again, once; an error answer is an
// RPCError whose text names only its code; an HTTP refusal says which.
func TestClientErrors(t *testing.T) {
	s, c := newServer(t)
	if _, err := c.ReadResource(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.known = map[string]bool{}
	s.mu.Unlock()
	if _, err := c.ReadResource(context.Background(), "x"); err != nil || s.sessions != 2 {
		t.Fatalf("again: %v, %d sessions", err, s.sessions)
	}
	_, err := c.request(context.Background(), "prompts/list", nil)
	var re *RPCError
	if !errors.As(err, &re) || re.Code != -32601 || err.Error() != "JSON-RPC error -32601" {
		t.Fatalf("rpc error: %v", err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusUnauthorized) }))
	defer ts.Close()
	_, err = New("ecobot-mcp", ts.URL+"/mcp?token=hidden", "tok", ts.Client()).ReadResource(context.Background(), "x")
	if err == nil || err.Error() != "ecobot-mcp answered HTTP 401: the token isn't one it accepts (ECO_TOKEN)" {
		t.Fatalf("401: %v", err)
	}
	_, err = New("ecobot-mcp", "http://127.0.0.1:1/mcp", "tok", ts.Client()).ReadResource(context.Background(), "x")
	if err == nil || err.Error() != "ecobot-mcp can't be reached" {
		t.Fatalf("unreachable: %v", err)
	}
}

// A server refusing a session's every request with 400 is reported as
// that status, after one more session; a waiting initialize gives way to
// the caller's deadline.
func TestSessionRefused(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			Method string `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&m)
		if m.Method != "initialize" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.Header().Set("Mcp-Session-Id", "s1")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-06-18"}}`)
	}))
	t.Cleanup(ts.Close)
	c := New("ecobot-mcp", ts.URL+"/mcp", "", ts.Client())
	_, err := c.ReadResource(context.Background(), "ecobot://status")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 400 {
		t.Fatalf("err %v", err)
	}
	c.initMu <- struct{}{} // an initialize under way
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.ReadResource(ctx, "ecobot://status"); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting: %v", err)
	}
	<-c.initMu
}
