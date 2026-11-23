package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/robdevops/signalbot/addon"
)

// The chats and people of the tests: Alice's DM with the bot, and a group
// Alice and Bob are in.
const (
	aliceDM = "c_alice"
	group   = "c_group"
	alice   = "u_alice"
	bob     = "u_bob"
)

// syncBuffer is a log a test can read while the server may write it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// client drives a server over pipes, as signalbot would, and checks that
// every line the server writes is a valid JSON-RPC message.
type client struct {
	t      *testing.T
	s      *server
	in     *io.PipeWriter
	served chan error
	done   sync.WaitGroup
	stop   context.CancelFunc

	mu      sync.Mutex
	id      int
	waiting map[string]chan response
}

// rpcIn is a message as the client reads it.
type rpcIn struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Result  json.RawMessage `json:"result"`
	Error   *rpcError       `json:"error"`
}

// testServer is a server keeping its state in dir, reaching ecobot-mcp at
// eco (and irrigation-mcp at irr, if not nil), with its log in logs.
func testServer(t *testing.T, dir string, eco, irr *fakeEco, logs io.Writer) *server {
	t.Helper()
	vars := map[string]string{"ECO_STATE_DIR": dir, "ECO_MCP_URL": eco.url(), "ECO_TOKEN": testToken}
	if irr != nil {
		vars["ECO_IRRIGATION_MCP_URL"] = irr.url()
	}
	cfg, err := loadConfig(func(k string) string { return vars[k] })
	if err != nil {
		t.Fatal(err)
	}
	s, err := newServer(cfg, time.Now, &http.Client{Timeout: 10 * time.Second}, log.New(logs, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.base = ctx
	t.Cleanup(func() { cancel(); s.bg.Wait() })
	return s
}

// connect serves s over pipes, and initializes the session as a bot on
// network, showing buttons if buttons.
func connect(t *testing.T, s *server, network string, buttons bool) *client {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	c := &client{t: t, s: s, in: inW, served: make(chan error, 1), stop: cancel, waiting: map[string]chan response{}}
	go func() {
		err := s.srv.Run(ctx, inR, outW)
		outW.Close()
		c.served <- err
	}()
	c.done.Add(1)
	go func() {
		defer c.done.Done()
		c.read(outR)
	}()
	t.Cleanup(c.close)
	var r initializeResult
	c.result("initialize", map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities": map[string]any{"experimental": map[string]any{
			addon.KeyAddon: addon.Capability{Version: addon.Version, Network: network, Buttons: buttons},
		}},
	}, &r)
	if r.ProtocolVersion != protocolVersion || r.Capabilities.Experimental[addon.KeyAddon].Version != addon.Version || r.ServerInfo.Name != "ecobridge" {
		t.Fatalf("initialize: %+v", r)
	}
	return c
}

// read checks and dispatches each line the server writes.
func (c *client) read(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 8<<20)
	for sc.Scan() {
		line := sc.Bytes()
		var m rpcIn
		dec := json.NewDecoder(bytes.NewReader(line))
		if err := dec.Decode(&m); err != nil || dec.More() || m.JSONRPC != "2.0" {
			c.t.Errorf("stdout has a line that isn't one JSON-RPC message: %.200s", line)
			continue
		}
		switch {
		case m.Method != "" && len(m.ID) == 0: // a notification
		case len(m.ID) > 0 && m.Method == "" && (m.Error == nil) != (len(m.Result) == 0):
			c.mu.Lock()
			ch := c.waiting[string(m.ID)]
			delete(c.waiting, string(m.ID))
			c.mu.Unlock()
			if ch != nil {
				ch <- response{ID: m.ID, Result: m.Result, Error: m.Error}
			}
		default:
			c.t.Errorf("stdout has a message that is neither a response nor a notification: %.200s", line)
		}
	}
}

// close ends the session as signalbot does, by closing stdin, and waits for
// the server to finish.
func (c *client) close() {
	if c.in == nil {
		return
	}
	c.in.Close()
	c.in = nil
	select {
	case err := <-c.served:
		if err != nil {
			c.t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		c.t.Error("the server didn't stop")
	}
	c.stop()
	c.done.Wait()
}

// request sends a request and waits for its response.
func (c *client) request(method string, params any) response {
	c.t.Helper()
	c.mu.Lock()
	c.id++
	id := strconv.Itoa(c.id)
	ch := make(chan response, 1)
	c.waiting[id] = ch
	c.mu.Unlock()
	data, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": method, "params": params})
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.in.Write(append(data, '\n')); err != nil {
		c.t.Fatal(err)
	}
	select {
	case r := <-ch:
		return r
	case <-time.After(15 * time.Second):
		c.t.Fatalf("no answer to %s", method)
	}
	return response{}
}

// result is a request's result, which must not be an error.
func (c *client) result(method string, params any, v any) {
	c.t.Helper()
	r := c.request(method, params)
	if r.Error != nil {
		c.t.Fatalf("%s: error %d %s", method, r.Error.Code, r.Error.Message)
	}
	if err := json.Unmarshal(r.Result.(json.RawMessage), v); err != nil {
		c.t.Fatalf("%s: %v", method, err)
	}
}

// from is the context of a message sent now by user in chat.
func from(chat, user string) callContext {
	return callContext{Chat: chat, Sender: user, Ref: "r_1", Addressed: true, Group: chat != aliceDM, Sent: time.Now().Unix(),
		Deadline: time.Now().Add(15 * time.Second).Unix()}
}

// tool calls a tool as the bot does, with the message's context in _meta.
func (c *client) tool(name string, args map[string]string, ctx callContext) toolResult {
	c.t.Helper()
	var r toolResult
	c.result("tools/call", map[string]any{
		"name": name, "arguments": args,
		"_meta": map[string]any{vendor + "context": ctx},
	}, &r)
	return r
}

// command is /name args from user in chat, as a direct command.
func (c *client) command(name, args, chat, user string) toolResult {
	c.t.Helper()
	return c.tool(name, map[string]string{"args": args}, from(chat, user))
}

// press is a press of a button with data under post, by user in chat:
// the toast it answers.
func (c *client) press(post, data, chat, user string) string {
	c.t.Helper()
	ctx := from(chat, user)
	ctx.Deadline = 0
	return words(c.tool(pressTool, map[string]string{"press": data, "post": post}, ctx))
}

// outbox is the outbox page after cursor.
func (c *client) outbox(cursor string) outboxPage {
	c.t.Helper()
	var r readResult
	c.result("resources/read", uriParams{outboxURI + "/" + cursor}, &r)
	if len(r.Contents) != 1 || r.Contents[0].MimeType != "application/json" {
		c.t.Fatalf("read %+v", r)
	}
	var p outboxPage
	if err := json.Unmarshal([]byte(r.Contents[0].Text), &p); err != nil {
		c.t.Fatal(err)
	}
	return p
}

// next is the ops queued since cursor, and the cursor past them.
func (c *client) next(cursor string) ([]outboxOp, string) {
	c.t.Helper()
	p := c.outbox(cursor)
	for _, o := range p.Ops {
		if why := checkOp(o); why != "" {
			c.t.Errorf("the bot would refuse %s: %+v", why, o)
		}
	}
	return p.Ops, p.Cursor
}

// checkOp is why the bot would refuse o's markup (signalbot's
// internal/features/mcp/buttons.go and addon/schema.json), or "".
func checkOp(o outboxOp) string {
	label := func(s string) bool {
		return s != "" && strings.TrimSpace(s) == s && utf8.RuneCountInString(s) <= 32
	}
	grid := func(n int, cols func(int) int) bool {
		if n > 5 {
			return false
		}
		for i := range n {
			if c := cols(i); c == 0 || c > 5 {
				return false
			}
		}
		return true
	}
	buttons, keys := len(o.Buttons) > 0, len(o.Keyboard) > 0
	switch {
	case o.Op != "post" && o.Op != "edit":
		return "an op that is neither post nor edit"
	case buttons != (o.OnPress != ""):
		return "buttons without onPress, or onPress without buttons"
	case buttons && o.OnPress != pressTool:
		return "another onPress"
	case (buttons || keys || o.RemoveKeyboard) && len(o.Images) > 1:
		return "buttons or a keyboard and more than one image"
	case buttons && (keys || o.RemoveKeyboard), keys && o.RemoveKeyboard:
		return "buttons and a keyboard"
	case !grid(len(o.Buttons), func(i int) int { return len(o.Buttons[i]) }) || !grid(len(o.Keyboard), func(i int) int { return len(o.Keyboard[i]) }):
		return "more than 5 rows of 5"
	case o.Op == "edit" && (keys || o.RemoveKeyboard || o.Silent || o.Post == "" || o.Chat == "" || o.Text == "" && len(o.Images) == 0):
		return "a malformed edit"
	case o.Op == "post" && o.Text == "" && len(o.Images) == 0:
		return "an empty post"
	}
	for _, row := range o.Buttons {
		for _, b := range row {
			if !label(b.Label) || b.Data == "" || len(b.Data) > 64 {
				return "a button's label or data"
			}
		}
	}
	var seen []string
	for _, row := range o.Keyboard {
		for _, k := range row {
			if !label(k.Label) || slices.Contains(seen, k.Label) || !strings.HasPrefix(k.Command, "/") {
				return "a key"
			}
			seen = append(seen, k.Label)
		}
	}
	return ""
}

// words is a tool result's text.
func words(r toolResult) string {
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" {
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// pictures are a tool result's images, decoded.
func pictures(r toolResult) []string {
	var out []string
	for _, c := range r.Content {
		if c.Type == "image" {
			b, _ := base64.StdEncoding.DecodeString(c.Data)
			out = append(out, string(b))
		}
	}
	return out
}

// opImages are an op's images, decoded.
func opImages(o outboxOp) []string {
	var out []string
	for _, im := range o.Images {
		b, _ := base64.StdEncoding.DecodeString(im.Data)
		out = append(out, string(b))
	}
	return out
}

// labels are a markup's labels, row by row.
func labels(rows [][]addon.Button) [][]string {
	var out [][]string
	for _, r := range rows {
		var l []string
		for _, b := range r {
			l = append(l, b.Label)
		}
		out = append(out, l)
	}
	return out
}

// dataOf is the data of the button labelled lbl, or "".
func dataOf(rows [][]addon.Button, lbl string) string {
	for _, r := range rows {
		for _, b := range r {
			if b.Label == lbl {
				return b.Data
			}
		}
	}
	return ""
}

// eventually waits for cond, failing after a few seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never: %s", what)
}

// setup is a fake ecobot-mcp, and a server on network over it, connected.
func setup(t *testing.T, network string, buttons bool) (*fakeEco, *server, *client, *syncBuffer) {
	t.Helper()
	eco := newFake(t)
	logs := &syncBuffer{}
	s := testServer(t, t.TempDir(), eco, nil, logs)
	return eco, s, connect(t, s, network, buttons), logs
}

// The tools are all the bot's, never the model's, and every keyboard
// key's command is one of them.
func TestTools(t *testing.T) {
	_, _, c, _ := setup(t, "signal", false)
	var r struct {
		Tools []tool `json:"tools"`
	}
	c.result("tools/list", map[string]any{}, &r)
	var names []string
	for _, tl := range r.Tools {
		if !slices.Equal(tl.Meta.Visibility, []string{"bot"}) {
			t.Errorf("%s is visible to %v", tl.Name, tl.Meta.Visibility)
		}
		names = append(names, tl.Name)
	}
	want := []string{"status", "rain", "weather", "temperature", "humidity", "air_quality", "particulates", "wind", "alerts", "keyboard", pressTool}
	if !slices.Equal(names, want) {
		t.Fatalf("tools %v, want %v", names, want)
	}
	for _, row := range keyboard() {
		for _, k := range row {
			if !slices.Contains(names, strings.TrimPrefix(k.Command, "/")) {
				t.Errorf("key %q runs %s, no tool of EcoBridge's", k.Label, k.Command)
			}
		}
	}
}

// On Signal, a chart command answers with the chart itself, from the call
// ecobot's own buttons make: summary of its readings over 1d, or the
// period after the command; Status with the report and the gauges.
func TestCommandsSignal(t *testing.T) {
	eco, _, c, logs := setup(t, "signal", false)
	r := c.command("rain", "", group, alice)
	if words(r) != chartWords("rain", "1d") || !slices.Equal(pictures(r), []string{string(fakePNG("rain 1d"))}) {
		t.Fatalf("/rain: %+v", r)
	}
	r = c.command("particulates", "7D", aliceDM, alice)
	if words(r) != chartWords("pm2.5+pm10+pm1", "7d") {
		t.Fatalf("/particulates 7D: %q", words(r))
	}
	calls := eco.called()
	if len(calls) != 2 {
		t.Fatalf("calls %+v", calls)
	}
	got, _ := json.Marshal(calls[0])
	if string(got) != `{"Name":"summary","Args":{"chart":true,"period":"1d","readings":["rain"]},"Meta":{"chart_image":"png","chart_points":"drawn"}}` {
		t.Fatalf("/rain called %s", got)
	}
	if fmt := calls[1].Args["period"]; fmt != "7d" {
		t.Fatalf("/particulates 7D called %+v", calls[1])
	}
	for _, args := range []string{"8d", "7d please", "week"} {
		if r := c.command("wind", args, group, bob); words(r) != usage(commands[7]) || len(pictures(r)) != 0 {
			t.Errorf("/wind %s: %+v", args, r)
		}
	}
	r = c.command("status", "", group, bob)
	if words(r) != "Outdoor 21.5 °C, humidity 60%" || !slices.Equal(pictures(r), []string{string(fakePNG("gauges Outdoor 21.5 °C, humidity 60%"))}) {
		t.Fatalf("/status: %+v", r)
	}
	eco.set(func(f *fakeEco) { f.noPic, f.report = true, "" })
	if r := c.command("status", "", group, bob); words(r) != "Nothing to report right now." || len(pictures(r)) != 0 {
		t.Fatalf("/status without a picture: %+v", r)
	}
	if ops, _ := c.next("0"); len(ops) != 0 {
		t.Fatalf("Signal posts %+v", ops)
	}
	if strings.Contains(logs.String(), "21.5") || strings.Contains(logs.String(), testToken) || strings.Contains(logs.String(), "127.0.0.1") {
		t.Fatalf("the log holds a reading, the token or the URL:\n%s", logs)
	}
}

// ecobot-mcp's refusal is said in its own words; a service that can't be
// reached, or refuses the token, is said plainly, and the log says why
// without the URL or the token.
func TestCommandFailures(t *testing.T) {
	eco, s, c, logs := setup(t, "signal", false)
	r, _ := s.draw(context.Background(), "summary", chartArgs([]string{"nothing"}, "1d"), true)
	if r != nil {
		t.Fatal("drew nothing")
	}
	if _, err := s.draw(context.Background(), "summary", chartArgs([]string{"nothing"}, "1d"), true); say(err) != "There are no nothing readings." {
		t.Fatalf("refusal: %v", err)
	}
	eco.set(func(f *fakeEco) { f.down = true })
	if r := c.command("rain", "", group, alice); words(r) != serviceDown {
		t.Fatalf("down: %q", words(r))
	}
	eco.set(func(f *fakeEco) { f.down = false })
	s.eco = newClientFor(s, eco.url(), "wrong")
	if r := c.command("status", "", group, alice); words(r) != serviceDown {
		t.Fatalf("wrong token: %q", words(r))
	}
	if !strings.Contains(logs.String(), "HTTP 401: the token isn't one it accepts (ECO_TOKEN)") || !strings.Contains(logs.String(), "HTTP 503") {
		t.Fatalf("log:\n%s", logs)
	}
	if strings.Contains(logs.String(), "wrong") || strings.Contains(logs.String(), testToken) || strings.Contains(logs.String(), eco.ts.URL) {
		t.Fatalf("the log holds the token or the URL:\n%s", logs)
	}
}

// Answers that come as an event stream are read as well as JSON, and a
// session the service forgot (a restart) is made again.
func TestStreamAndSession(t *testing.T) {
	eco, _, c, _ := setup(t, "signal", false)
	eco.set(func(f *fakeEco) { f.sse = true })
	if r := c.command("humidity", "1y", group, alice); words(r) != chartWords("humidity", "1y") {
		t.Fatalf("SSE: %+v", r)
	}
	eco.forget()
	if r := c.command("status", "", group, alice); !strings.HasPrefix(words(r), "Outdoor") {
		t.Fatalf("after a restart: %+v", r)
	}
	eco.mu.Lock()
	n := eco.n
	eco.mu.Unlock()
	if n != 2 {
		t.Fatalf("%d sessions", n)
	}
}

// On Telegram, a chart command posts the chart with its period buttons,
// the chart's own marked; a private chat first gets the keyboard, once.
func TestTelegramChart(t *testing.T) {
	_, _, c, _ := setup(t, "telegram", true)
	if r := c.command("rain", "", aliceDM, alice); len(r.Content) != 0 {
		t.Fatalf("/rain answered %+v", r)
	}
	ops, cur := c.next("0")
	if len(ops) != 2 {
		t.Fatalf("ops %+v", ops)
	}
	kb := ops[0]
	if kb.Op != "post" || kb.Chat != aliceDM || kb.Text != keyboardOn || len(kb.Keyboard) != 3 || kb.Keyboard[0][1] != (addon.Key{Label: "🌧️ Rain", Command: "/rain"}) ||
		kb.Keyboard[2][2] != (addon.Key{Label: alertsKey, Command: "/alerts"}) || len(kb.Buttons) != 0 {
		t.Fatalf("keyboard %+v", kb)
	}
	ch := ops[1]
	if ch.Op != "post" || ch.Chat != aliceDM || ch.Text != chartWords("rain", "1d") || !slices.Equal(opImages(ch), []string{string(fakePNG("rain 1d"))}) ||
		ch.OnPress != pressTool || ch.Silent {
		t.Fatalf("chart %+v", ch)
	}
	if got := labels(ch.Buttons); !slices.Equal(got[0], []string{"• 1D", "7D", "1M", "3M", "1Y"}) || len(got) != 1 || ch.Buttons[0][1].Data != "p:7d" {
		t.Fatalf("buttons %v", got)
	}
	c.command("temperature", "3m", aliceDM, alice)
	ops, _ = c.next(cur)
	if len(ops) != 1 || ops[0].Text != chartWords("temperature", "3m") || labels(ops[0].Buttons)[0][3] != "• 3M" {
		t.Fatalf("second command %+v", ops)
	}
	c.command("wind", "", group, bob) // a group gets no keyboard
	if ops, _ := c.next(ops[0].ID); len(ops) != 1 || len(ops[0].Keyboard) != 0 || ops[0].Chat != group {
		t.Fatalf("group %+v", ops)
	}
}

// A period button redraws its chart over that period and edits the same
// post; 🔄 draws it again; a press under a post no longer kept, or with
// data it never had, is out of date.
func TestPressPeriod(t *testing.T) {
	eco, _, c, _ := setup(t, "telegram", true)
	c.command("rain", "", group, alice)
	ops, cur := c.next("0")
	post := ops[0]
	if toast := c.press(post.ID, "p:7d", group, bob); toast != "" {
		t.Fatalf("toast %q", toast)
	}
	ops, cur = c.next(cur)
	if len(ops) != 1 {
		t.Fatalf("ops %+v", ops)
	}
	e := ops[0]
	if e.Op != "edit" || e.Post != post.ID || e.Chat != group || e.Text != chartWords("rain", "7d") || !slices.Equal(opImages(e), []string{string(fakePNG("rain 7d"))}) ||
		e.OnPress != pressTool || !slices.Equal(labels(e.Buttons)[0], []string{"1D", "• 7D", "1M", "3M", "1Y"}) {
		t.Fatalf("edit %+v", e)
	}
	calls := eco.called()
	if last := calls[len(calls)-1]; last.Args["period"] != "7d" || last.Meta["chart_image"] != "png" {
		t.Fatalf("redraw called %+v", last)
	}
	if toast := c.press(post.ID, "r", group, alice); toast != "" {
		t.Fatalf("🔄 toast %q", toast)
	}
	if ops, _ := c.next(cur); len(ops) != 1 || ops[0].Text != chartWords("rain", "7d") {
		t.Fatalf("🔄 %+v", ops)
	}
	if toast := c.press("nonce.999", "p:7d", group, bob); toast != outOfDate {
		t.Fatalf("unknown post: %q", toast)
	}
	if toast := c.press(post.ID, "p:2w", group, bob); toast != outOfDate {
		t.Fatalf("unknown period: %q", toast)
	}
	if toast := c.press(post.ID, "p:7d", aliceDM, alice); toast != outOfDate {
		t.Fatalf("another chat: %q", toast)
	}
}

// A press whose chart takes long answers "Drawing…" at once, and the edit
// follows when the chart is ready.
func TestPressSlow(t *testing.T) {
	old := pressWait
	pressWait = 50 * time.Millisecond
	t.Cleanup(func() { pressWait = old })
	eco, _, c, _ := setup(t, "telegram", true)
	c.command("wind", "", group, alice)
	ops, cur := c.next("0")
	eco.set(func(f *fakeEco) { f.slow = 300 * time.Millisecond })
	if toast := c.press(ops[0].ID, "p:1y", group, bob); toast != "Drawing 1Y…" {
		t.Fatalf("toast %q", toast)
	}
	eventually(t, "the edit", func() bool {
		ops, _ := c.next(cur)
		return len(ops) == 1 && ops[0].Op == "edit" && ops[0].Text == chartWords("wind", "1y")
	})
}

// Status on Telegram carries a 🔄, which reads it again into the same
// post, its report fitted to a caption.
func TestPressStatus(t *testing.T) {
	eco, _, c, logs := setup(t, "telegram", true)
	c.command("status", "", group, bob)
	ops, cur := c.next("0")
	if len(ops) != 1 || ops[0].Text != "Outdoor 21.5 °C, humidity 60%" || len(ops[0].Images) != 1 || dataOf(ops[0].Buttons, "🔄") != "r" {
		t.Fatalf("status %+v", ops)
	}
	long := strings.Repeat("Indoor 20.1 °C, a long line of the report\n", 60)
	eco.set(func(f *fakeEco) { f.report = long })
	if toast := c.press(ops[0].ID, "r", group, alice); toast != "Refreshed" {
		t.Fatalf("toast %q", toast)
	}
	ops, _ = c.next(cur)
	if len(ops) != 1 || ops[0].Op != "edit" || !strings.HasSuffix(ops[0].Text, "\n…") || len(ops[0].Text) > 1100 || len(ops[0].Images) != 1 {
		t.Fatalf("edit %+v", ops)
	}
	eco.set(func(f *fakeEco) { f.down = true })
	if toast := c.press(ops[0].Post, "r", group, alice); toast != noRefresh {
		t.Fatalf("down: %q", toast)
	}
	if strings.Contains(logs.String(), "Indoor") || strings.Contains(logs.String(), "Outdoor") {
		t.Fatalf("the log holds the report:\n%s", logs)
	}
}

// /keyboard off hides the keyboard and keeps it hidden; /keyboard brings
// it back. Elsewhere it says the buttons are Telegram's, in private.
func TestKeyboard(t *testing.T) {
	_, _, c, _ := setup(t, "telegram", true)
	c.command("keyboard", "off", aliceDM, alice)
	ops, cur := c.next("0")
	if len(ops) != 1 || !ops[0].RemoveKeyboard || ops[0].Text != keyboardOff {
		t.Fatalf("off %+v", ops)
	}
	c.command("rain", "", aliceDM, alice)
	ops, cur = c.next(cur)
	if len(ops) != 1 || len(ops[0].Keyboard) != 0 {
		t.Fatalf("hidden, then /rain: %+v", ops)
	}
	c.command("keyboard", "", aliceDM, alice)
	if ops, _ := c.next(cur); len(ops) != 1 || len(ops[0].Keyboard) != 3 {
		t.Fatalf("on %+v", ops)
	}
	if r := c.command("keyboard", "", group, bob); words(r) != keyboardTG {
		t.Fatalf("group: %q", words(r))
	}
	if r := c.command("keyboard", "sideways", aliceDM, alice); words(r) != "Try /keyboard or /keyboard off." {
		t.Fatalf("bad: %q", words(r))
	}

	_, _, sig, _ := setup(t, "signal", false)
	if r := sig.command("keyboard", "", aliceDM, alice); words(r) != keyboardTG {
		t.Fatalf("Signal: %q", words(r))
	}
}

// A keyboard tap is its label sent as a message, which the bot runs as
// its key's command: each key's command answers as that command does.
func TestKeyboardTap(t *testing.T) {
	eco, _, c, _ := setup(t, "signal", false)
	for _, row := range keyboard() {
		for _, k := range row {
			name := strings.TrimPrefix(k.Command, "/")
			r := c.command(name, "", aliceDM, alice)
			if words(r) == "" {
				t.Errorf("key %q: %+v", k.Label, r)
			}
		}
	}
	var readings []string
	for _, call := range eco.called() {
		readings = append(readings, strings.Join(func() []string {
			var out []string
			for _, r := range call.Args["readings"].([]any) {
				out = append(out, r.(string))
			}
			return out
		}(), "+"))
	}
	if want := []string{"rain", "weather", "temperature", "humidity", "air", "pm2.5+pm10+pm1", "wind"}; !slices.Equal(readings, want) {
		t.Fatalf("the keys' charts %v, want %v", readings, want)
	}
}

// The example MCP JSON in the README names the server eco (so its
// settings are ECO_), has a direct command for each tool but the press's,
// and the addon block the alerts need.
func TestReadmeExample(t *testing.T) {
	data, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```json\n\\s*(\\{\"mcpServers\".*?)\n\\s*```").FindSubmatch(data)
	if m == nil {
		t.Fatal("no example in the README")
	}
	var file struct {
		Servers map[string]struct {
			Command      string `json:"command"`
			ChatCommands map[string]struct {
				Tool   string `json:"tool"`
				Direct bool   `json:"direct"`
			} `json:"chat_commands"`
			Addon map[string]any `json:"addon"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(m[1], &file); err != nil {
		t.Fatalf("the example isn't JSON: %v", err)
	}
	ex := file.Servers
	eco, ok := ex["eco"]
	if !ok || eco.Addon["announce"] != true || eco.Addon["post"] != true {
		t.Fatalf("example %+v", ex)
	}
	s := &server{}
	for _, tl := range s.tools() {
		if tl.Name == pressTool {
			continue
		}
		if cc, ok := eco.ChatCommands[tl.Name]; !ok || cc.Tool != tl.Name || !cc.Direct {
			t.Errorf("/%s: %+v", tl.Name, cc)
		}
	}
	if len(eco.ChatCommands) != len(s.tools())-1 {
		t.Errorf("%d commands", len(eco.ChatCommands))
	}
	for _, d := range []string{"docs/DETAILS.md"} {
		if _, err := os.Stat(filepath.Clean(d)); err != nil {
			t.Error(err)
		}
	}
}

// The settings: defaults, and errors that name the setting without
// repeating a URL or the token.
func TestConfig(t *testing.T) {
	get := func(vars map[string]string) func(string) string { return func(k string) string { return vars[k] } }
	c, err := loadConfig(get(map[string]string{"ECO_STATE_DIR": "/x", "ECO_TOKEN": " tok "}))
	if err != nil || c.MCPURL != defaultMCPURL || c.Token != "tok" || c.IrrigationURL != "" || c.MemLimit != 64<<20 {
		t.Fatalf("defaults: %+v, %v", c, err)
	}
	for _, tc := range []struct {
		vars map[string]string
		want string
	}{
		{map[string]string{}, "ECO_STATE_DIR is not set"},
		{map[string]string{"ECO_STATE_DIR": "/x", "ECO_MCP_URL": "ftp://h/mcp"}, "ECO_MCP_URL must start with http:// or https://"},
		{map[string]string{"ECO_STATE_DIR": "/x", "ECO_MCP_URL": "https://user:pw@h/mcp"}, "ECO_MCP_URL must not hold a user or password"},
		{map[string]string{"ECO_STATE_DIR": "/x", "ECO_IRRIGATION_MCP_URL": "irrigation"}, "ECO_IRRIGATION_MCP_URL must start with"},
		{map[string]string{"ECO_STATE_DIR": "/x", "ECO_TOKEN": "a b"}, "ECO_TOKEN has a space"},
		{map[string]string{"ECO_STATE_DIR": "/x", "ECO_MEMLIMIT": "1MiB"}, "ECO_MEMLIMIT: \"1MiB\" is too small"},
	} {
		_, err := loadConfig(get(tc.vars))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: %v, want %q", tc.vars, err, tc.want)
		}
		if err != nil && (strings.Contains(err.Error(), "pw") || strings.Contains(err.Error(), "a b")) {
			t.Errorf("%v: the error repeats a secret: %v", tc.vars, err)
		}
	}
	c, err = loadConfig(get(map[string]string{"ECO_STATE_DIR": "/x", "ECO_IRRIGATION_MCP_URL": "http://127.0.0.1:8766/mcp", "ECO_MEMLIMIT": "1GiB"}))
	if err != nil || c.IrrigationURL == "" || c.MemLimit != 1<<30 {
		t.Fatalf("irrigation: %+v, %v", c, err)
	}
}

// chartWords is the words the fake's chart of what over period goes with:
// its title, then its caption.
func chartWords(what, period string) string {
	return what + " over " + period + "\n\n" + fakeCaption(what, period)
}

// A command drawing more charts than an answer holds answers with the
// first two and the caption, and posts the rest after it, two to a post.
func TestManyCharts(t *testing.T) {
	for _, network := range []string{"signal", "telegram"} {
		eco, _, c, logs := setup(t, network, network == "telegram")
		eco.set(func(f *fakeEco) { f.charts = 5 })
		r := c.command("weather", "", aliceDM, alice)
		if want := "weather over 1d\nweather over 1d #2\n\n" + fakeCaption("weather", "1d"); words(r) != want || len(pictures(r)) != 2 {
			t.Fatalf("%s: answer %q, %d pictures", network, words(r), len(pictures(r)))
		}
		var got []string
		ops, _ := c.next("0")
		for _, o := range ops {
			if o.Text == "weather over 1d #3\nweather over 1d #4" && len(o.Images) == 2 || o.Text == "weather over 1d #5" && len(o.Images) == 1 {
				got = append(got, o.Text)
			}
		}
		if len(got) != 2 || !strings.Contains(logs.String(), "charts: 3 more posted after the answer") {
			t.Fatalf("%s: posts %q\n%s", network, got, logs)
		}
	}
}

// Of two presses redrawing the same post, the newer's chart stays even
// when the older's finishes last.
func TestPressNewestWins(t *testing.T) {
	_, s, c, logs := setup(t, "telegram", true)
	c.command("rain", "", group, alice)
	ops, cur := c.next("0")
	post := ops[0].ID
	older := s.startDraw(post, group)
	newer := s.startDraw(post, group)
	ctx := context.Background()
	if got := s.redraw(ctx, post, group, newer, chartArgs([]string{"rain"}, "1m")); got != "" {
		t.Fatalf("newer: %q", got)
	}
	if got := s.redraw(ctx, post, group, older, chartArgs([]string{"rain"}, "7d")); got != "" {
		t.Fatalf("older: %q", got)
	}
	ops, _ = c.next(cur)
	if len(ops) != 1 || ops[0].Text != chartWords("rain", "1m") {
		t.Fatalf("ops %+v", ops)
	}
	if !strings.Contains(logs.String(), "press: an earlier press's redraw dropped") {
		t.Fatalf("log:\n%s", logs)
	}
}
