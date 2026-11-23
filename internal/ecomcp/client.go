// Package ecomcp is a minimal MCP client over Streamable HTTP, for
// ecobot-mcp and irrigation-mcp: initialize (keeping the Mcp-Session-Id),
// tools/call and resources/read, each a JSON-RPC request POSTed to the
// server's URL with its bearer token, answered as one JSON message or as a
// text/event-stream of them. It uses only the standard library.
//
// Nothing here logs: an error names the HTTP status or the JSON-RPC code,
// never the URL, the token or what the server said.
package ecomcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Protocol is the MCP revision asked for in initialize: one ecobot-mcp's
// SDK still serves to a client that reads and polls rather than listens.
const Protocol = "2025-06-18"

// maxBody caps one response, an SSE stream's included: a few charts'
// PNGs in base64.
const maxBody = 64 << 20

// Client is one MCP server at a URL. It is safe for concurrent use; the
// session is made at the first request and again when the server forgets
// it (a restart).
type Client struct {
	url, token string
	http       *http.Client
	name       string // what errors call the server: "ecobot-mcp"

	initMu chan struct{} // one initialize at a time: held by a send
	mu     sync.Mutex
	id     int64
	sess   *session // nil until initialized
}

// session is an initialized connection: its ID (none if the server keeps
// no sessions) and the revision agreed.
type session struct {
	id, version string
}

// New is the server at url, sent token as a bearer token ("" for none),
// over hc. name is what its errors call it.
func New(name, url, token string, hc *http.Client) *Client {
	return &Client{name: name, url: url, token: token, http: hc, initMu: make(chan struct{}, 1)}
}

// StatusError is an HTTP status the server answered with.
type StatusError struct {
	Name string
	Code int
}

func (e *StatusError) Error() string {
	why := ""
	switch e.Code {
	case 401:
		why = ": the token isn't one it accepts (ECO_TOKEN)"
	case 403:
		why = ": the token was refused"
	case 404:
		why = ": nothing at that path (the URL ends in /mcp)"
	case 421:
		why = ": it doesn't answer to that host name (its MCP_ALLOWED_HOSTS)"
	}
	return fmt.Sprintf("%s answered HTTP %d%s", e.Name, e.Code, why)
}

// RPCError is the server's JSON-RPC error answer. Message is the server's
// own words: show it to no one and log only Code.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string { return "JSON-RPC error " + strconv.Itoa(e.Code) }

// errSession is a request the server refused for its session, gone since
// (a restart): initialize again and retry.
var errSession = errors.New("session expired")

// sessionError is errSession with the status the server answered (404, or
// 400), reported as that status when making the session again didn't help.
type sessionError struct{ code int }

func (e *sessionError) Error() string        { return errSession.Error() }
func (e *sessionError) Is(target error) bool { return target == errSession }

// asStatus is err with a sessionError made the StatusError it came from.
func (c *Client) asStatus(err error) error {
	var se *sessionError
	if errors.As(err, &se) {
		return &StatusError{c.name, se.code}
	}
	return err
}

// Content is one block of a tool's result.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"` // an image's, base64
	MimeType string `json:"mimeType,omitempty"`
}

// ToolResult is tools/call's result.
type ToolResult struct {
	Content []Content                  `json:"content"`
	IsError bool                       `json:"isError,omitempty"`
	Meta    map[string]json.RawMessage `json:"_meta,omitempty"`
}

// Resource is one of resources/read's contents: text, or a blob in base64.
type Resource struct {
	URI      string `json:"uri"`
	MimeType string `json:"mimeType,omitempty"`
	Text     string `json:"text,omitempty"`
	Blob     string `json:"blob,omitempty"`
}

// CallTool calls the tool name with args, and meta as the request's _meta
// (nil for none).
func (c *Client) CallTool(ctx context.Context, name string, args any, meta map[string]any) (ToolResult, error) {
	if args == nil {
		args = map[string]any{}
	}
	params := map[string]any{"name": name, "arguments": args}
	if meta != nil {
		params["_meta"] = meta
	}
	var r ToolResult
	raw, err := c.request(ctx, "tools/call", params)
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	return r, err
}

// ReadResource reads the resource at uri.
func (c *Client) ReadResource(ctx context.Context, uri string) ([]Resource, error) {
	var r struct {
		Contents []Resource `json:"contents"`
	}
	raw, err := c.request(ctx, "resources/read", map[string]string{"uri": uri})
	if err == nil {
		err = json.Unmarshal(raw, &r)
	}
	return r.Contents, err
}

// request sends one request in the session, made first if need be, and
// makes the session again once if the server forgot it.
func (c *Client) request(ctx context.Context, method string, params any) (json.RawMessage, error) {
	for try := 0; ; try++ {
		s, err := c.session(ctx)
		if err != nil {
			return nil, err
		}
		raw, err := c.post(ctx, s, method, params, true)
		if errors.Is(err, errSession) && try == 0 {
			c.forget(s)
			continue
		}
		return raw, c.asStatus(err)
	}
}

// session is the current session, initialized now if there is none.
func (c *Client) session(ctx context.Context) (*session, error) {
	select {
	case c.initMu <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-c.initMu }()
	c.mu.Lock()
	s := c.sess
	c.mu.Unlock()
	if s != nil {
		return s, nil
	}
	s = &session{}
	init := map[string]any{
		"protocolVersion": Protocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "ecobridge", "version": "1"},
	}
	raw, err := c.post(ctx, s, "initialize", init, true)
	if err != nil {
		return nil, c.asStatus(err)
	}
	var r struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if json.Unmarshal(raw, &r) != nil || r.ProtocolVersion == "" {
		return nil, fmt.Errorf("%s's initialize answer has no protocol version", c.name)
	}
	s.version = r.ProtocolVersion
	if _, err := c.post(ctx, s, "notifications/initialized", nil, false); err != nil {
		return nil, c.asStatus(err)
	}
	c.mu.Lock()
	c.sess = s
	c.mu.Unlock()
	return s, nil
}

// forget drops s, if it is still the session, so the next request makes
// another.
func (c *Client) forget(s *session) {
	c.mu.Lock()
	if c.sess == s {
		c.sess = nil
	}
	c.mu.Unlock()
}

// post sends one message: a request and its answer, or a
// notification. For initialize, it keeps the session ID the server gives.
func (c *Client) post(ctx context.Context, s *session, method string, params any, request bool) (json.RawMessage, error) {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if params != nil {
		msg["params"] = params
	}
	var id int64
	if request {
		c.mu.Lock()
		c.id++
		id = c.id
		c.mu.Unlock()
		msg["id"] = id
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("%s's URL can't be used", c.name)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if s.id != "" {
		req.Header.Set("Mcp-Session-Id", s.id)
	}
	if s.version != "" {
		req.Header.Set("Mcp-Protocol-Version", s.version)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%s can't be reached", c.name)
	}
	defer resp.Body.Close()
	if method == "initialize" && resp.StatusCode < 300 {
		s.id = resp.Header.Get("Mcp-Session-Id")
	}
	switch {
	case (resp.StatusCode == 404 || resp.StatusCode == 400) && s.id != "" && method != "initialize":
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &sessionError{resp.StatusCode}
	case resp.StatusCode >= 300:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, &StatusError{c.name, resp.StatusCode}
	case !request:
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, nil
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	r := io.LimitReader(resp.Body, maxBody)
	if mt == "text/event-stream" {
		return c.stream(r, id)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("%s's answer was cut off", c.name)
	}
	return c.answer(data, id)
}

// reply is a JSON-RPC message as read: the answer sought, or anything else
// the server sends on the way.
type reply struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Result json.RawMessage `json:"result"`
	Error  *RPCError       `json:"error"`
}

// answer reads one JSON message as the answer to request id; ok is false
// for a message that isn't it (a notification, a request of the server's).
func (c *Client) answer(data []byte, id int64) (json.RawMessage, error) {
	raw, ok, err := match(data, id)
	if err == nil && !ok {
		err = fmt.Errorf("%s's answer isn't one", c.name)
	}
	return raw, err
}

// match reads one message, and reports whether it answers request id.
func match(data []byte, id int64) (json.RawMessage, bool, error) {
	var m reply
	if json.Unmarshal(data, &m) != nil {
		return nil, false, nil
	}
	if m.Method != "" || string(m.ID) != strconv.FormatInt(id, 10) {
		return nil, false, nil
	}
	if m.Error != nil {
		return nil, true, m.Error
	}
	if len(m.Result) == 0 {
		return nil, true, errors.New("an answer with neither result nor error")
	}
	return m.Result, true, nil
}

// stream reads a text/event-stream until the event that answers request
// id, passing over the others.
func (c *Client) stream(r io.Reader, id int64) (json.RawMessage, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), maxBody)
	var data []string
	flush := func() (json.RawMessage, bool, error) {
		if len(data) == 0 {
			return nil, false, nil
		}
		joined := strings.Join(data, "\n")
		data = data[:0]
		return match([]byte(joined), id)
	}
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			if raw, ok, err := flush(); ok {
				return raw, err
			}
			continue
		}
		if v, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(v, " "))
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("%s's answer is too large", c.name)
		}
		return nil, fmt.Errorf("%s's answer was cut off", c.name)
	}
	if raw, ok, err := flush(); ok {
		return raw, err
	}
	return nil, fmt.Errorf("%s's event stream ended without the answer", c.name)
}
