package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/robdevops/ecobridge/internal/ecomcp"
	"github.com/robdevops/signalbot/addon"
)

// pollEvery is how often the alert logs are read.
const pollEvery = 30 * time.Second

// pictureWait is how long an alert waits for its chart before it goes
// without it.
const pictureWait = 8 * time.Second

// feedLog is an alert log EcoBridge reads: ecobot-mcp's, or
// irrigation-mcp's. unexpiredFirst: at the first start, its unexpired
// alerts are still news (irrigation's battery and pause), rather than
// starting after its newest.
type feedLog struct {
	name           string // the mark's key, and what the log calls it
	uri            string
	unexpiredFirst bool
}

var (
	ecobotLog     = feedLog{name: "ecobot", uri: alertsURI}
	irrigationLog = feedLog{name: "irrigation", uri: irrigationURI, unexpiredFirst: true}
)

// event is one alert, as the log gives it (ecobot's lib/alert_log.py).
type event struct {
	ID    int64  `json:"id"`
	Kind  string `json:"kind"`
	Time  string `json:"time"`
	Title string `json:"title"`
	Text  string `json:"text"`
	Link  *struct {
		Label string `json:"label"`
		URL   string `json:"url"`
	} `json:"link"`
	Chart *struct {
		DrawnBy *drawnBy `json:"drawn_by"`
	} `json:"chart"`
}

// feed is a read of an alert log: the alerts after since, its newest id,
// and its identity.
type feed struct {
	Alerts   []event `json:"alerts"`
	LastID   int64   `json:"last_id"`
	Identity string  `json:"identity"`
}

// watchAlerts reads the alert logs every pollEvery until ctx ends, from
// when the bot has initialized: before then, whether its network shows
// buttons isn't known, and an alert posted without them would stay so.
func (s *server) watchAlerts(ctx context.Context, every time.Duration) {
	if !s.waitReady(ctx) {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.pollAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// readyCheck is how often watchAlerts looks whether the bot has
// initialized.
var readyCheck = 250 * time.Millisecond

// waitReady waits until the bot has initialized (it has said its network),
// reporting false if ctx ends first.
func (s *server) waitReady(ctx context.Context) bool {
	t := time.NewTicker(readyCheck)
	defer t.Stop()
	for s.srv.Network() == "" {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
	return true
}

// pollAll reads each alert log once.
func (s *server) pollAll(ctx context.Context) {
	s.poll(ctx, ecobotLog, s.eco)
	if s.irrigation != nil {
		s.poll(ctx, irrigationLog, s.irrigation)
	}
}

// read is the alert log after since, unexpired ones only.
func (s *server) read(ctx context.Context, client *ecomcp.Client, l feedLog, since int64) (feed, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	contents, err := client.ReadResource(ctx, l.uri+"?since="+strconv.FormatInt(max(since, 0), 10))
	var f feed
	if err == nil && (len(contents) == 0 || json.Unmarshal([]byte(contents[0].Text), &f) != nil) {
		err = fmt.Errorf("its alerts aren't JSON")
	}
	return f, err
}

// poll delivers what is new in an alert log: each unexpired alert after
// the last one handled, oldest first, the mark kept after each. With no
// mark (the first start) it begins after the newest, as what came before
// is not news. A log that isn't the one the mark is from (its identity
// another, or its newest id behind the mark: ecobot-mcp on a new
// alerts.sqlite) goes on after the alerts from before it was last read
// through, or after its newest.
func (s *server) poll(ctx context.Context, l feedLog, client *ecomcp.Client) {
	started := s.now()
	f, err := s.read(ctx, client, l, s.markOf(l.name).ID)
	s.mu.Lock()
	was := s.down[l.name]
	s.down[l.name] = err != nil
	s.mu.Unlock()
	if err != nil {
		if !was {
			s.log.Printf("alerts: %s's log can't be read: %s; trying every %s", l.name, why(err), pollEvery)
		}
		return
	}
	if was {
		s.log.Printf("alerts: %s's log read again", l.name)
	}
	s.mu.Lock()
	first := s.marks[l.name] == nil
	s.mu.Unlock()
	m := s.markOf(l.name)
	switch {
	case first: // the first start
		start := f.LastID
		if l.unexpiredFirst {
			if all, err := s.read(ctx, client, l, 0); err == nil && len(all.Alerts) > 0 {
				start = all.Alerts[0].ID - 1
				f = all
			}
		}
		s.setMark(l.name, mark{ID: start, Identity: f.Identity})
	case m.Identity != f.Identity || m.ID > f.LastID: // another log
		all, err := s.read(ctx, client, l, 0)
		if err != nil {
			return
		}
		start := all.LastID
		s.mu.Lock()
		seen := s.seen[l.name]
		s.mu.Unlock()
		if !seen.IsZero() {
			for _, e := range all.Alerts {
				if t, err := time.Parse(time.RFC3339, e.Time); err == nil && !t.Before(seen.Truncate(time.Second)) {
					start = e.ID - 1
					break
				}
			}
		}
		s.log.Printf("alerts: %s's log is another than the last alert handled is from; going on after alert %d", l.name, start)
		s.setMark(l.name, mark{ID: start, Identity: all.Identity})
		f = all
	}
	for _, e := range f.Alerts {
		if e.ID <= s.markOf(l.name).ID {
			continue
		}
		s.deliver(ctx, e)
		s.setMark(l.name, mark{ID: e.ID, Identity: f.Identity})
	}
	if f.LastID > s.markOf(l.name).ID { // only expired alerts since: passed over
		s.setMark(l.name, mark{ID: f.LastID, Identity: f.Identity})
	}
	s.mu.Lock()
	s.seen[l.name] = started
	s.mu.Unlock()
}

// markOf is a log's mark; zero if there is none.
func (s *server) markOf(name string) mark {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.marks[name]; m != nil {
		return *m
	}
	return mark{}
}

// setMark keeps a log's mark, saved at once.
func (s *server) setMark(name string, m mark) {
	s.mu.Lock()
	old := s.marks[name]
	same := old != nil && *old == m
	s.marks[name] = &m
	s.mu.Unlock()
	if !same {
		s.save()
	}
}

// subscribers are the chats that get alerts of type k, in order.
func (s *server) subscribers(k string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for chat, st := range s.chats {
		if st.subscribed(k) {
			out = append(out, chat)
		}
	}
	slices.Sort(out)
	return out
}

// deliver posts an alert to each chat subscribed to its type: its text,
// with its link, and its chart drawn again by ecobot-mcp if it has one;
// silent unless the chat turned the sound on for its type. On Telegram it
// carries the chart's period buttons, 🔄 and 🔔. It returns how many
// chats it was posted to.
func (s *server) deliver(ctx context.Context, e event) int {
	text := strings.TrimSpace(e.Text)
	if e.Kind == "" || text == "" {
		s.log.Printf("alert %d: no type or text, passed over", e.ID)
		return 0
	}
	chats := s.subscribers(e.Kind)
	if len(chats) == 0 {
		return 0
	}
	text = clamp(text, 3000, "")
	link := "" // a footer, kept when the text is cut to a caption
	if e.Link != nil && e.Link.URL != "" && (strings.HasPrefix(e.Link.URL, "https://") || strings.HasPrefix(e.Link.URL, "http://")) {
		lbl := strings.NewReplacer("[", "(", "]", ")").Replace(clamp(strings.TrimSpace(e.Link.Label), 60, "link"))
		link = "\n\n[" + lbl + "](" + e.Link.URL + ")"
	}
	var png []byte
	var call *drawnBy
	if e.Chart != nil && e.Chart.DrawnBy != nil && e.Chart.DrawnBy.Tool != "" {
		dctx, cancel := context.WithTimeout(ctx, pictureWait)
		charts, err := s.draw(dctx, e.Chart.DrawnBy.Tool, e.Chart.DrawnBy.Arguments, false)
		cancel()
		if err == nil && len(charts) == 1 {
			png, call = charts[0].PNG, charts[0].DrawnBy
			if call == nil {
				call = e.Chart.DrawnBy
			}
		} else {
			s.log.Printf("alert %d: its chart couldn't be drawn (%s); sent without it", e.ID, why(err))
		}
	}
	if png != nil && utf16Len(link) < maxCaption/2 {
		text = fitTo(text, maxCaption-utf16Len(link)) + link
	} else if png != nil {
		text = fitCaption(text + link)
	} else {
		text += link
	}
	var img []addon.Image
	if png != nil {
		img = []addon.Image{image(png)} // encoded once, for every chat
	}
	sent := 0
	for _, chat := range chats {
		s.mu.Lock()
		st := s.chats[chat]
		quiet, group := !st.loud(e.Kind), st.Group
		s.mu.Unlock()
		op := addon.Op{Op: "post", Chat: chat, Text: text, Silent: quiet}
		op.Images = img
		var p *post
		if s.buttons() {
			p = &post{Chat: chat, Group: group, Kind: kindAlert, Text: text, Call: call, Alert: e.Kind, Pic: png != nil, At: s.now()}
			op.Buttons, op.OnPress = s.markup(p), pressTool
		}
		id := s.queueID(op)
		if id == "" {
			continue
		}
		sent++
		if p != nil {
			p.ID = id
			s.remember(p)
		}
	}
	s.log.Printf("alert %d (%s): to %d chats, %d picture", e.ID, e.Kind, sent, btoi(png != nil))
	return sent
}

// setAll turns every alert type on or off.
func (st *settings) setAll(on bool) {
	st.All, st.Off, st.On = on, nil, nil
}

// setKind turns type k on or off. Turning off the last one of avail is
// turning them all off, so a type added later stays off too.
func (st *settings) setKind(k string, on bool, avail []string) {
	if st.All {
		st.Off = slices.DeleteFunc(st.Off, func(x string) bool { return x == k })
		if !on {
			st.Off = append(st.Off, k)
			if !slices.ContainsFunc(avail, func(x string) bool { return !slices.Contains(st.Off, x) }) {
				st.setAll(false)
			}
		}
		return
	}
	st.On = slices.DeleteFunc(st.On, func(x string) bool { return x == k })
	if on {
		st.On = append(st.On, k)
	}
}

// setLoud turns type k's sound on or off.
func (st *settings) setLoud(k string, on bool) {
	st.Loud = slices.DeleteFunc(st.Loud, func(x string) bool { return x == k })
	if on {
		st.Loud = append(st.Loud, k)
	}
}

// alertsHelp says how to change the settings with words.
const alertsHelp = "Change them with /alerts on, /alerts off, /alerts rain off or /alerts sound on."

// alertsCommand is /alerts: this chat's settings, after the change its
// arguments ask for, if any: on or off, a type on or off, the sound on or
// off (all types, or one). Anyone in an allowed chat may change them.
func (s *server) alertsCommand(ctx context.Context, c *addon.Context, args string) addon.Result {
	if !fromChat(c) {
		return addon.Text(noChat)
	}
	ctx, cancel := within(ctx, c)
	defer cancel()
	s.offerKeyboard(c)
	avail := s.available(ctx)
	f := strings.Fields(strings.ToLower(args))
	onWord := func(w string) (bool, bool) {
		switch w {
		case "on", "yes", "1":
			return true, true
		case "off", "no", "0":
			return false, true
		}
		return false, false
	}
	var said string
	bad := func(msg string) addon.Result {
		return addon.Text(msg + " " + kindsHelp(avail))
	}
	s.mu.Lock()
	switch {
	case len(f) == 0:
	case len(f) == 1:
		on, ok := onWord(f[0])
		if !ok {
			s.mu.Unlock()
			return bad("Try /alerts on or /alerts off.")
		}
		s.chat(c).setAll(on)
		said = "Alerts" + onOff(on) + " in this chat."
	case len(f) == 2 && f[0] == "sound":
		on, ok := onWord(f[1])
		if !ok {
			s.mu.Unlock()
			return bad("Try /alerts sound on or /alerts sound off.")
		}
		st := s.chat(c)
		for _, k := range avail {
			st.setLoud(k, on)
		}
		said = map[bool]string{true: "Alerts now make a sound in this chat.", false: "Alerts are silent in this chat."}[on]
	case len(f) == 2 || len(f) == 3 && f[1] == "sound":
		k := kindOf(f[0])
		on, ok := onWord(f[len(f)-1])
		if k == "" || !slices.Contains(avail, k) {
			s.mu.Unlock()
			return bad("There are no " + clamp(f[0], 30, "") + " alerts here.")
		}
		if !ok {
			s.mu.Unlock()
			return bad("Try /alerts " + f[0] + " on or /alerts " + f[0] + " off.")
		}
		if len(f) == 3 {
			s.chat(c).setLoud(k, on)
			said = named(k) + map[bool]string{true: " now make a sound in this chat.", false: " are silent in this chat."}[on]
		} else {
			s.chat(c).setKind(k, on, avail)
			said = named(k) + onOff(on) + " in this chat."
		}
	default:
		s.mu.Unlock()
		return bad(alertsHelp)
	}
	if said != "" && s.chats[c.Chat] == nil { // past maxChats
		s.mu.Unlock()
		s.log.Printf("/alerts: settings not kept, %d chats already", maxChats)
		return addon.Text("That couldn't be kept: EcoBridge already keeps the settings of as many chats as it can.")
	}
	text := menuText(s.chats[c.Chat], avail)
	if said != "" {
		text = said + "\n\n" + text
		s.log.Printf("/alerts: settings changed")
	}
	if !s.buttons() {
		s.mu.Unlock()
		s.save()
		return addon.Text(text + "\n\n" + alertsHelp)
	}
	p := &post{Chat: c.Chat, Group: c.Group, Kind: kindMenu, Text: text, At: s.now()}
	op := addon.Op{Op: "post", Chat: c.Chat, Text: text, Buttons: s.markupLocked(p), OnPress: pressTool}
	s.mu.Unlock()
	if p.ID = s.queueID(op); p.ID == "" {
		s.save()
		return addon.Text(text)
	}
	s.remember(p)
	s.save()
	return addon.Result{}
}

// kindsHelp names the types there are.
func kindsHelp(avail []string) string {
	return "The types: " + strings.Join(avail, ", ") + "."
}

// menuText is what the /alerts menu says: what is on, off, and has sound.
func menuText(st *settings, avail []string) string {
	var on, off, loud []string
	for _, k := range avail {
		if st.subscribed(k) {
			on = append(on, label(k))
			if st.loud(k) {
				loud = append(loud, label(k))
			}
		} else {
			off = append(off, label(k))
		}
	}
	or := func(l []string, none string) string {
		if len(l) == 0 {
			return none
		}
		return strings.Join(l, ", ")
	}
	return "🔔 Alerts in this chat\n✅ On: " + or(on, "nothing") + "\n🔕 Off: " + or(off, "nothing") + "\n🔊 With sound: " + or(loud, "none (alerts are silent)")
}

// menuRows are the /alerts menu's buttons: a toggle for each type and all
// on or off, with, in a private chat, the sound toggles a press away.
func (s *server) menuRows(st *settings, avail []string, group, sounds bool) [][]addon.Button {
	var rows [][]addon.Button
	var row []addon.Button
	add := func(b addon.Button) {
		row = append(row, b)
		if len(row) == 3 {
			rows, row = append(rows, row), nil
		}
	}
	if sounds && !group {
		for _, k := range avail {
			if st.subscribed(k) {
				add(toggle(label(k), st.loud(k), "🔊", "🔇", "ks:"+k+":"))
			}
		}
		if row != nil {
			rows = append(rows, row)
		}
		return append(rows, []addon.Button{{Label: "🔔 Alerts ▸", Data: "v:a"}})
	}
	for _, k := range avail {
		add(toggle(label(k), st.subscribed(k), "✅", "🔕", "k:"+k+":"))
	}
	if row != nil {
		rows = append(rows, row)
	}
	last := []addon.Button{{Label: "All on", Data: "all:1"}, {Label: "All off", Data: "all:0"}}
	if !group {
		last = append(last, addon.Button{Label: "🔊 Sound ▸", Data: "v:s"})
	}
	return append(rows, last)
}
