package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/robdevops/ecobridge/internal/ecomcp"
)

// newClientFor is a client of the fake at url with token.
func newClientFor(_ *server, url, token string) *ecomcp.Client {
	return ecomcp.New("ecobot-mcp", url, token, &http.Client{Timeout: 10 * time.Second})
}

// rainAlert and gustAlert are alerts as ecobot-mcp logs them: rain with a
// link, gusts with the chart it carries.
func rainAlert() event {
	e := event{Kind: "rain", Title: "Rain", Text: "🌧️ It's started raining: 0.4 mm so far"}
	e.Link = &struct {
		Label string `json:"label"`
		URL   string `json:"url"`
	}{"radar", "https://example.com/radar"}
	return e
}

func gustAlert() event {
	e := event{Kind: "gusts", Title: "Gusts", Text: "💨 Gusts of 62 km/h"}
	e.Chart = &struct {
		DrawnBy *drawnBy `json:"drawn_by"`
	}{&drawnBy{Tool: "summary", Arguments: map[string]any{"readings": []any{"wind"}, "period": "1d", "chart": true},
		Periods: []periodLabel{{"1d", "1D"}, {"7d", "7D"}}}}
	return e
}

// The settings: /alerts on, off, a type on or off (by its words), the
// sound; and what /alerts says. A chat with none gets nothing.
func TestAlertSettings(t *testing.T) {
	_, s, c, logs := setup(t, "signal", false)
	r := c.command("alerts", "", group, alice)
	if !strings.Contains(words(r), "✅ On: nothing") || !strings.HasSuffix(words(r), alertsHelp) {
		t.Fatalf("/alerts: %q", words(r))
	}
	if s.chats[group].subscribed("rain") {
		t.Fatal("a chat with no settings gets alerts")
	}
	for _, tc := range []struct{ args, said string }{
		{"on", "Alerts on in this chat."},
		{"Rain OFF", "Rain alerts off in this chat."},
		{"temperature off", "Temperature crossing alerts off in this chat."},
		{"pollen off", "Pollen & asthma alerts off in this chat."},
		{"sound on", "Alerts now make a sound in this chat."},
		{"uv sound off", "UV alerts are silent in this chat."},
	} {
		if r := c.command("alerts", tc.args, group, bob); !strings.HasPrefix(words(r), tc.said+"\n\n🔔 Alerts in this chat\n") {
			t.Errorf("/alerts %s: %q", tc.args, words(r))
		}
	}
	st := s.chats[group]
	if !st.All || !slices.Equal(st.Off, []string{"rain", "temps", "pollen_and_asthma"}) || st.subscribed("rain") || !st.subscribed("gusts") ||
		!st.loud("gusts") || st.loud("uv") {
		t.Fatalf("settings %+v", st)
	}
	if r := c.command("alerts", "", group, alice); !strings.Contains(words(r), "🔕 Off: rain, temperature crossing, pollen & asthma") ||
		!strings.Contains(words(r), "🔊 With sound: gusts, particulates, forecast changes") {
		t.Fatalf("/alerts: %q", words(r))
	}
	for _, args := range []string{"maybe", "snow off", "rain maybe", "irrigation_pause on", "a b c d"} {
		if r := c.command("alerts", args, group, alice); strings.Contains(words(r), "in this chat.") || !strings.Contains(words(r), "The types: rain, gusts") {
			t.Errorf("/alerts %s: %q", args, words(r))
		}
	}
	c.command("alerts", "off", group, alice)
	if st := s.chats[group]; st.All || st.subscribed("gusts") {
		t.Fatalf("off: %+v", st)
	}
	c.command("alerts", "wind on", group, alice) // gusts, by another word
	if st := s.chats[group]; !st.subscribed("gusts") || st.subscribed("rain") {
		t.Fatalf("wind on: %+v", st)
	}
	if strings.Contains(logs.String(), "rain") || strings.Contains(logs.String(), "wind") {
		t.Fatalf("the log holds the arguments:\n%s", logs)
	}

	// Turning off every type, one by one, is turning them all off: a type
	// added later stays off.
	var st2 settings
	st2.setAll(true)
	avail := []string{"rain", "gusts"}
	st2.setKind("rain", false, avail)
	st2.setKind("gusts", false, avail)
	if st2.All || st2.subscribed("uv") {
		t.Fatalf("all off one by one: %+v", st2)
	}
}

// ecobot-mcp's sources decide the types offered; irrigation-mcp's come
// with ECO_IRRIGATION_MCP_URL.
func TestAvailable(t *testing.T) {
	eco := newFake(t)
	eco.set(func(f *fakeEco) { f.sources = []string{"Ecowitt"} })
	s := testServer(t, t.TempDir(), eco, newFake(t), &syncBuffer{})
	got := s.available(context.Background())
	if want := []string{"rain", "gusts", "uv", "temps", "irrigation_battery", "irrigation_pause"}; !slices.Equal(got, want) {
		t.Fatalf("available %v, want %v", got, want)
	}
}

// Alerts reach only the chats subscribed to their type, silently unless
// the chat turned the sound on, with their link and their chart drawn
// again (without fetching); none from before the first start is sent.
func TestAlertDelivery(t *testing.T) {
	eco, s, c, logs := setup(t, "signal", false)
	eco.addAlert(rainAlert()) // before the first start: not news
	ctx := context.Background()
	s.pollAll(ctx)
	if m := s.markOf("ecobot"); m.ID != 1 || m.Identity != "log-a" {
		t.Fatalf("mark %+v", m)
	}
	c.command("alerts", "on", aliceDM, alice)
	c.command("alerts", "on", group, bob)
	c.command("alerts", "rain off", group, bob)
	c.command("alerts", "gusts sound on", aliceDM, alice)
	eco.addAlert(rainAlert())
	eco.addAlert(gustAlert())
	s.pollAll(ctx)
	ops, cur := c.next("0")
	if len(ops) != 3 {
		t.Fatalf("ops %+v", ops)
	}
	rain := ops[0]
	if rain.Chat != aliceDM || rain.Text != "🌧️ It's started raining: 0.4 mm so far\n\n[radar](https://example.com/radar)" || !rain.Silent || len(rain.Images) != 0 || len(rain.Buttons) != 0 {
		t.Fatalf("rain %+v", rain)
	}
	var to []string
	for _, o := range ops[1:] {
		to = append(to, o.Chat)
		if o.Text != "💨 Gusts of 62 km/h" || !slices.Equal(opImages(o), []string{string(fakePNG("wind 1d"))}) || o.Silent != (o.Chat == group) {
			t.Errorf("gusts %+v", o)
		}
	}
	if !slices.Equal(to, []string{aliceDM, group}) {
		t.Fatalf("gusts to %v", to)
	}
	calls := eco.called()
	if len(calls) != 1 || calls[0].Meta["fetch"] != false || calls[0].Meta["chart_points"] != "drawn" {
		t.Fatalf("the chart's call %+v", calls)
	}
	s.pollAll(ctx)
	if ops, _ := c.next(cur); len(ops) != 0 {
		t.Fatalf("sent again: %+v", ops)
	}
	c.command("alerts", "off", aliceDM, alice)
	eco.addAlert(rainAlert())
	s.pollAll(ctx)
	if ops, _ := c.next(cur); len(ops) != 0 {
		t.Fatalf("after /alerts off: %+v", ops)
	}
	if l := logs.String(); strings.Contains(l, "raining") || strings.Contains(l, "62") || strings.Contains(l, "radar") || !strings.Contains(l, "alert 3 (gusts): to 2 chats, 1 picture") {
		t.Fatalf("log:\n%s", l)
	}
}

// The last alert handled survives a restart: nothing is sent twice, and
// what came while EcoBridge was down is sent. A log replaced by another
// (its identity) goes on after its newest.
func TestAlertRestart(t *testing.T) {
	eco := newFake(t)
	dir := t.TempDir()
	s := testServer(t, dir, eco, nil, &syncBuffer{})
	c := connect(t, s, "signal", false)
	c.command("alerts", "on", group, alice)
	eco.addAlert(rainAlert())
	s.pollAll(context.Background()) // the first start: after alert 1
	eco.addAlert(rainAlert())
	s.pollAll(context.Background())
	if ops, _ := c.next("0"); len(ops) != 1 {
		t.Fatalf("before the restart %+v", ops)
	}
	c.close()

	eco.addAlert(gustAlert()) // while it was down
	s = testServer(t, dir, eco, nil, &syncBuffer{})
	c = connect(t, s, "signal", false)
	ops, _ := c.next("0") // the outbox as it was saved, then the new alert
	s.pollAll(context.Background())
	ops2, cur := c.next("0")
	if len(ops2) != len(ops)+1 || ops2[len(ops2)-1].Text != "💨 Gusts of 62 km/h" {
		t.Fatalf("after the restart %+v", ops2)
	}
	if m := s.markOf("ecobot"); m.ID != 3 {
		t.Fatalf("mark %+v", m)
	}

	eco.set(func(f *fakeEco) {
		f.identity, f.alerts = "log-b", nil
	})
	old := gustAlert()
	old.Time = time.Now().Add(-time.Hour).Format(time.RFC3339)
	eco.addAlert(old)
	s.pollAll(context.Background())
	if m := s.markOf("ecobot"); m.ID != 1 || m.Identity != "log-b" {
		t.Fatalf("another log: mark %+v", m)
	}
	if ops, _ := c.next(cur); len(ops) != 0 {
		t.Fatalf("another log's old alert was sent: %+v", ops)
	}
	eco.addAlert(rainAlert())
	s.pollAll(context.Background())
	if ops, _ := c.next(cur); len(ops) != 1 || !strings.HasPrefix(ops[0].Text, "🌧️") {
		t.Fatalf("another log's new alert: %+v", ops)
	}
}

// irrigation-mcp's alerts come from its own log, with a mark of its own;
// at the first start its unexpired alerts are still news.
func TestIrrigationAlerts(t *testing.T) {
	eco, irr := newFake(t), newFake(t)
	irr.addAlert(event{Kind: "irrigation_battery", Text: "🔋 The controller's battery is at 10%"})
	s := testServer(t, t.TempDir(), eco, irr, &syncBuffer{})
	c := connect(t, s, "telegram", true)
	c.command("alerts", "irrigation_battery on", group, alice)
	_, cur := c.next("0")
	s.pollAll(context.Background())
	ops, _ := c.next(cur)
	if len(ops) != 1 || ops[0].Text != "🔋 The controller's battery is at 10%" || !ops[0].Silent || labels(ops[0].Buttons)[0][0] != "🔔 ▸" || len(ops[0].Buttons) != 1 {
		t.Fatalf("irrigation %+v", ops)
	}
	if m := s.markOf("irrigation"); m.ID != 1 {
		t.Fatalf("mark %+v", m)
	}
}

// On Telegram an alert's chart carries its period buttons, 🔔 and 🔄: the
// 🔔 opens its toggles (sound only in a private chat), which change the
// chat's settings; 🔄 and the periods redraw the chart and keep the
// alert's text.
func TestAlertButtons(t *testing.T) {
	eco, s, c, _ := setup(t, "telegram", true)
	s.pollAll(context.Background())
	c.command("alerts", "on", aliceDM, alice)
	c.command("alerts", "on", group, bob)
	_, cur := c.next("0")
	eco.addAlert(gustAlert())
	s.pollAll(context.Background())
	ops, cur := c.next(cur)
	if len(ops) != 2 {
		t.Fatalf("ops %+v", ops)
	}
	dm, grp := ops[0], ops[1]
	if got := labels(dm.Buttons); len(got) != 2 || !slices.Equal(got[0], []string{"• 1D", "7D", "1M", "3M", "1Y"}) || !slices.Equal(got[1], []string{"🔔 ▸", "🔄"}) || dm.OnPress != pressTool {
		t.Fatalf("buttons %v", got)
	}
	if toast := c.press(dm.ID, "b", aliceDM, alice); toast != "" {
		t.Fatalf("🔔: %q", toast)
	}
	ops, cur = c.next(cur)
	if len(ops) != 1 || ops[0].Op != "edit" || ops[0].Text != dm.Text || len(ops[0].Images) != 0 ||
		!slices.Equal(labels(ops[0].Buttons)[2], []string{"✅ Alert"}) || !slices.Equal(labels(ops[0].Buttons)[3], []string{"🔇 Sound"}) {
		t.Fatalf("🔔 opened %+v", ops)
	}
	if toast := c.press(dm.ID, "s:1", aliceDM, alice); toast != "Gusts alerts now make a sound" || !s.chats[aliceDM].loud("gusts") {
		t.Fatalf("sound: %q", toast)
	}
	_, cur = c.next(cur)
	c.press(grp.ID, "b", group, bob)
	ops, cur = c.next(cur)
	if len(ops) != 1 || len(ops[0].Buttons) != 3 {
		t.Fatalf("a group's 🔔 has no sound: %+v", ops)
	}
	if toast := c.press(grp.ID, "s:1", group, bob); toast != staleButton {
		t.Fatalf("sound in a group: %q", toast)
	}
	if toast := c.press(grp.ID, "a:0", group, bob); toast != "Gusts alerts off in this chat" || s.chats[group].subscribed("gusts") {
		t.Fatalf("alert off: %q", toast)
	}
	ops, cur = c.next(cur)
	if len(ops) != 1 || !slices.Equal(labels(ops[0].Buttons)[2], []string{"🔕 Alert"}) {
		t.Fatalf("off %+v", ops)
	}
	if toast := c.press(dm.ID, "p:7d", aliceDM, alice); toast != "" {
		t.Fatalf("period: %q", toast)
	}
	ops, cur = c.next(cur)
	if len(ops) != 1 || ops[0].Text != dm.Text || !slices.Equal(opImages(ops[0]), []string{string(fakePNG("wind 7d"))}) ||
		!slices.Equal(labels(ops[0].Buttons)[0], []string{"1D", "• 7D", "1M", "3M", "1Y"}) || !slices.Equal(labels(ops[0].Buttons)[1], []string{"🔔 ▾", "🔄"}) {
		t.Fatalf("period %+v", ops)
	}
	c.press(dm.ID, "r", aliceDM, alice)
	if ops, _ := c.next(cur); len(ops) != 1 || ops[0].Text != dm.Text || len(ops[0].Images) != 1 {
		t.Fatalf("🔄 %+v", ops)
	}
	_ = eco
}

// The /alerts menu on Telegram: a toggle for each type, all on or off,
// and in a private chat the sound toggles.
func TestAlertMenu(t *testing.T) {
	_, s, c, _ := setup(t, "telegram", true)
	if r := c.command("alerts", "", aliceDM, alice); len(r.Content) != 0 {
		t.Fatalf("answered %+v", r)
	}
	ops, cur := c.next("0")
	menu := ops[len(ops)-1]
	if got := labels(menu.Buttons); len(got) != 4 || got[0][0] != "🔕 rain" || !slices.Equal(got[3], []string{"All on", "All off", "🔊 Sound ▸"}) {
		t.Fatalf("menu %v", got)
	}
	if toast := c.press(menu.ID, dataOf(menu.Buttons, "🔕 rain"), aliceDM, alice); toast != "Rain alerts on in this chat" || !s.chats[aliceDM].subscribed("rain") {
		t.Fatalf("rain on: %q", toast)
	}
	ops, cur = c.next(cur)
	if len(ops) != 1 || !strings.Contains(ops[0].Text, "✅ On: rain\n") || labels(ops[0].Buttons)[0][0] != "✅ rain" {
		t.Fatalf("edit %+v", ops)
	}
	c.press(menu.ID, "v:s", aliceDM, alice)
	ops, cur = c.next(cur)
	if got := labels(ops[0].Buttons); len(got) != 2 || !slices.Equal(got[0], []string{"🔇 rain"}) || got[1][0] != "🔔 Alerts ▸" {
		t.Fatalf("sound view %v", got)
	}
	if toast := c.press(menu.ID, "ks:rain:1", aliceDM, alice); toast != "Rain alerts now make a sound" {
		t.Fatalf("sound: %q", toast)
	}
	c.press(menu.ID, "all:0", aliceDM, alice)
	if s.chats[aliceDM].subscribed("rain") {
		t.Fatal("all off")
	}
	c.command("alerts", "", group, bob)
	ops, _ = c.next(cur)
	gm := ops[len(ops)-1]
	if got := labels(gm.Buttons); !slices.Equal(got[len(got)-1], []string{"All on", "All off"}) {
		t.Fatalf("a group's menu %v", got)
	}
	if toast := c.press(gm.ID, "v:s", group, bob); toast != staleButton {
		t.Fatalf("sound view in a group: %q", toast)
	}
}

// The posts with buttons survive a restart, so a press under one still
// redraws it; past maxPosts the oldest are out of date.
func TestPostsKept(t *testing.T) {
	eco := newFake(t)
	dir := t.TempDir()
	s := testServer(t, dir, eco, nil, &syncBuffer{})
	c := connect(t, s, "telegram", true)
	c.command("rain", "", group, alice)
	ops, _ := c.next("0")
	first := ops[0].ID
	c.close()

	s = testServer(t, dir, eco, nil, &syncBuffer{})
	c = connect(t, s, "telegram", true)
	if toast := c.press(first, "p:1m", group, bob); toast != "" {
		t.Fatalf("after a restart: %q", toast)
	}
	for i := 0; i < maxPosts; i++ {
		s.remember(&post{ID: "x", Chat: group, Kind: kindStatus})
	}
	if toast := c.press(first, "p:1m", group, bob); toast != outOfDate {
		t.Fatalf("past maxPosts: %q", toast)
	}
}

// A log that can't be read is said once in the log, and again when it can
// be; nothing is lost meanwhile.
func TestAlertLogDown(t *testing.T) {
	eco, s, c, logs := setup(t, "signal", false)
	c.command("alerts", "on", group, alice)
	s.pollAll(context.Background())
	eco.set(func(f *fakeEco) { f.down = true })
	s.pollAll(context.Background())
	s.pollAll(context.Background())
	eco.addAlert(rainAlert())
	eco.set(func(f *fakeEco) { f.down = false })
	s.pollAll(context.Background())
	if n := strings.Count(logs.String(), "alerts: ecobot's log can't be read: ecobot-mcp answered HTTP 503"); n != 1 {
		t.Fatalf("said %d times:\n%s", n, logs)
	}
	if !strings.Contains(logs.String(), "alerts: ecobot's log read again") {
		t.Fatalf("log:\n%s", logs)
	}
	if ops, _ := c.next("0"); len(ops) != 1 {
		t.Fatalf("ops %+v", ops)
	}
}

// The alert logs are read only once the bot has initialized, so an alert
// on Telegram is never posted before EcoBridge knows to give it buttons.
func TestAlertsWaitForBot(t *testing.T) {
	old := readyCheck
	readyCheck = 5 * time.Millisecond
	t.Cleanup(func() { readyCheck = old })
	eco := newFake(t)
	s := testServer(t, t.TempDir(), eco, nil, &syncBuffer{})
	ctx, cancel := context.WithCancel(context.Background())
	polled := make(chan struct{})
	go func() { defer close(polled); s.watchAlerts(ctx, time.Hour) }()
	t.Cleanup(func() { cancel(); <-polled })
	time.Sleep(50 * time.Millisecond)
	eco.mu.Lock()
	n := len(eco.reads)
	eco.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d reads before initialize", n)
	}
	connect(t, s, "telegram", true)
	eventually(t, "the first read", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.marks["ecobot"] != nil
	})
}

// An alert with a picture cut to fit its caption keeps its link, as a
// footer.
func TestAlertLinkKept(t *testing.T) {
	eco, s, c, _ := setup(t, "signal", false)
	c.command("alerts", "on", group, alice)
	s.pollAll(context.Background())
	e := gustAlert()
	e.Text = strings.Repeat("A line of pollen news, long enough to count.\n", 40)
	e.Link = rainAlert().Link
	eco.addAlert(e)
	s.pollAll(context.Background())
	ops, _ := c.next("0")
	if len(ops) != 1 || len(ops[0].Images) != 1 {
		t.Fatalf("ops %+v", ops)
	}
	if txt := ops[0].Text; !strings.HasSuffix(txt, "…\n\n[radar](https://example.com/radar)") || utf16Len(txt) > maxCaption {
		t.Fatalf("text %q", txt)
	}
}
