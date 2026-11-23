package main

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/robdevops/signalbot/addon"
)

// A button's data, which a press passes back (at most 64 bytes):
//
//	p:<period>             a chart's period button: drawn again over it
//	r                      🔄: Status read again, a chart drawn again
//	b, b:x                 an alert's 🔔: its toggles opened, or closed
//	a:1, a:0               under an alert: its type on or off here
//	s:1, s:0               under an alert: its type's sound on or off
//	k:<type>:1, k:<type>:0 the /alerts menu: a type on or off here
//	all:1, all:0           the /alerts menu: every type on or off
//	ks:<type>:1, …:0       the /alerts menu: a type's sound on or off
//	v:s, v:a               the /alerts menu: the sound toggles, or back
//
// Each press names its post, whose chart and text EcoBridge keeps
// (maxPosts of them), so it can edit it.

// The answers a press shows for a moment.
const (
	outOfDate   = "That chart is out of date, please ask again"
	staleButton = "That button is out of date, please ask again"
	noRefresh   = "Couldn't refresh, please try again"
)

// pressWait is how long a press waits for its chart before it answers
// "Drawing…", the chart following as an edit when it is ready: short of
// the bot's 10 seconds for a press. Tests shorten it.
var pressWait = 8 * time.Second

// drawTime is the longest a press's chart may take.
const drawTime = time.Minute

// markup is p's buttons now: its chart's periods, its 🔄 and 🔔, or the
// /alerts toggles; nil where the network shows none.
func (s *server) markup(p *post) [][]addon.Button {
	if !s.buttons() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.markupLocked(p)
}

// markupLocked is markup with s.mu held.
func (s *server) markupLocked(p *post) [][]addon.Button {
	var rows [][]addon.Button
	switch p.Kind {
	case kindChart:
		if row := periodRow(p.Call); row != nil {
			rows = append(rows, row)
		} else {
			rows = append(rows, []addon.Button{{Label: "🔄", Data: "r"}})
		}
	case kindStatus:
		rows = append(rows, []addon.Button{{Label: "🔄", Data: "r"}})
	case kindAlert:
		if row := periodRow(p.Call); row != nil {
			rows = append(rows, row)
		}
		row := []addon.Button{{Label: "🔔 ▸", Data: "b"}}
		if p.Bell {
			row[0] = addon.Button{Label: "🔔 ▾", Data: "b:x"}
		}
		if p.Call != nil {
			row = append(row, addon.Button{Label: "🔄", Data: "r"})
		}
		rows = append(rows, row)
		if p.Bell {
			st := s.chats[p.Chat]
			on := st.subscribed(p.Alert)
			rows = append(rows, []addon.Button{toggle("Alert", on, "✅", "🔕", "a:")})
			if on && !p.Group {
				rows = append(rows, []addon.Button{toggle("Sound", st.loud(p.Alert), "🔊", "🔇", "s:")})
			}
		}
	case kindMenu:
		rows = s.menuRows(s.chats[p.Chat], s.availableLocked(), p.Group, p.Sounds)
	}
	return rows
}

// toggle is a button that flips a setting: its word after the emoji for
// on or off, its data prefix then 1 to turn it on or 0 off.
func toggle(word string, on bool, yes, no, prefix string) addon.Button {
	if on {
		return addon.Button{Label: yes + " " + word, Data: prefix + "0"}
	}
	return addon.Button{Label: no + " " + word, Data: prefix + "1"}
}

// periodRow is a button for each period a chart is worth drawing over,
// the chart's own marked; nil without any.
func periodRow(d *drawnBy) []addon.Button {
	if d == nil {
		return nil
	}
	own := d.period()
	var row []addon.Button
	for _, p := range d.Periods {
		lbl := strings.TrimSpace(p.Label)
		if lbl == "" || utf8.RuneCountInString(lbl) > 28 || len("p:"+p.Period) > 64 || p.Period == "" {
			continue
		}
		if p.Period == own {
			lbl = "• " + lbl
		}
		row = append(row, addon.Button{Label: lbl, Data: "p:" + p.Period})
		if len(row) == 5 {
			break
		}
	}
	return row
}

// press answers a press of one of EcoBridge's buttons, by editing its
// post, and returns what to show the presser for a moment.
func (s *server) press(_ context.Context, c *addon.Context, pr addon.Press) string {
	if !fromChat(c) {
		return ""
	}
	s.mu.Lock()
	p := s.postByID(pr.Post, c.Chat)
	var kind string
	var call *drawnBy
	if p != nil {
		kind, call = p.Kind, p.Call
	}
	s.mu.Unlock()
	data := pr.Press
	switch {
	case p == nil:
		s.log.Printf("press: a post no longer kept")
		return outOfDate
	case strings.HasPrefix(data, "p:") && call != nil && (kind == kindChart || kind == kindAlert):
		period := strings.TrimPrefix(data, "p:")
		i := slices.IndexFunc(call.Periods, func(x periodLabel) bool { return x.Period == period })
		if i < 0 {
			return outOfDate
		}
		gen := s.startDraw(pr.Post, c.Chat)
		return s.later("Drawing "+call.Periods[i].Label+"…", func(ctx context.Context) string {
			return s.redraw(ctx, pr.Post, c.Chat, gen, call.withPeriod(period))
		})
	case data == "r" && kind == kindStatus:
		gen := s.startDraw(pr.Post, c.Chat)
		return s.later("Refreshing…", func(ctx context.Context) string { return s.refreshStatus(ctx, pr.Post, c.Chat, gen) })
	case data == "r" && call != nil && (kind == kindChart || kind == kindAlert):
		gen := s.startDraw(pr.Post, c.Chat)
		return s.later("Refreshing…", func(ctx context.Context) string { return s.redraw(ctx, pr.Post, c.Chat, gen, call.Arguments) })
	case kind == kindAlert:
		return s.alertButton(c, pr.Post, data)
	case kind == kindMenu:
		return s.menuButton(c, pr.Post, data)
	}
	return staleButton
}

// startDraw marks a press's redraw of post id in chat as the newest,
// returning its number for newest.
func (s *server) startDraw(id, chat string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := chat + " " + id
	s.drawing[k]++
	return s.drawing[k]
}

// newestLocked reports whether redraw gen of post id in chat is the newest
// press's, forgetting the count once it is: an older press finishing
// after a newer one would put back what the newer replaced. s.mu is held.
func (s *server) newestLocked(id, chat string, gen int) bool {
	k := chat + " " + id
	if s.drawing[k] != gen {
		s.log.Printf("press: an earlier press's redraw dropped, a newer one asked for")
		return false
	}
	delete(s.drawing, k)
	return true
}

// later runs f, a press's redraw, for at most drawTime, and returns its
// answer if it is done within pressWait; else busy, f's edit following
// when it is ready.
func (s *server) later(busy string, f func(ctx context.Context) string) string {
	done := make(chan string, 1)
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		ctx, cancel := context.WithTimeout(s.base, drawTime)
		defer cancel()
		done <- f(ctx)
	}()
	t := time.NewTimer(pressWait)
	defer t.Stop()
	select {
	case answer := <-done:
		return answer
	case <-t.C:
		return busy
	}
}

// redraw draws the chart of post id in chat again with args (another
// period, or the same for 🔄), and edits the post: the new chart, its
// buttons, and its text (an alert's kept as it was).
func (s *server) redraw(ctx context.Context, id, chat string, gen int, args map[string]any) string {
	s.mu.Lock()
	p := s.postByID(id, chat)
	var tool string
	if p != nil && p.Call != nil {
		tool = p.Call.Tool
	}
	s.mu.Unlock()
	if tool == "" {
		return outOfDate
	}
	start := s.now()
	charts, err := s.draw(ctx, tool, args, true)
	if err == nil && len(charts) != 1 {
		err = refusal(notDrawn)
	}
	if err != nil {
		s.mu.Lock()
		if s.drawing[chat+" "+id] == gen {
			delete(s.drawing, chat+" "+id)
		}
		s.mu.Unlock()
		s.log.Printf("press: chart %s in %dms", why(err), s.now().Sub(start).Milliseconds())
		return clamp(say(err), 190, noRefresh)
	}
	ch := charts[0]
	s.mu.Lock()
	if !s.newestLocked(id, chat, gen) {
		s.mu.Unlock()
		return ""
	}
	periods := p.Call.Periods
	p.Call = ch.DrawnBy
	if p.Call == nil {
		p.Call = &drawnBy{Tool: tool, Arguments: args, Periods: periods}
	}
	if p.Kind == kindChart {
		p.Text = fitCaption(chartText(charts))
	}
	op := addon.Op{Op: "edit", Chat: chat, Post: id, Text: p.Text, Images: []addon.Image{image(ch.PNG)}, OnPress: pressTool}
	op.Buttons = s.markupLocked(p)
	s.mu.Unlock()
	s.queue(op)
	s.save()
	s.log.Printf("press: chart drawn again in %dms", s.now().Sub(start).Milliseconds())
	return ""
}

// refreshStatus reads Status again into post id in chat. Without a
// picture this time, the old one stays and the words change.
func (s *server) refreshStatus(ctx context.Context, id, chat string, gen int) string {
	start := s.now()
	report, png, err := s.status(ctx)
	if err != nil {
		s.mu.Lock()
		if s.drawing[chat+" "+id] == gen {
			delete(s.drawing, chat+" "+id)
		}
		s.mu.Unlock()
		s.log.Printf("press: Status %s in %dms", why(err), s.now().Sub(start).Milliseconds())
		return noRefresh
	}
	s.mu.Lock()
	if !s.newestLocked(id, chat, gen) {
		s.mu.Unlock()
		return ""
	}
	p := s.postByID(id, chat)
	if p == nil {
		s.mu.Unlock()
		return outOfDate
	}
	op := addon.Op{Op: "edit", Chat: chat, Post: id, OnPress: pressTool}
	if png != nil {
		op.Images = []addon.Image{image(png)}
	}
	if png != nil || p.Pic {
		report = fitCaption(report) // a caption
	} else {
		report = fitTo(report, maxMessage)
	}
	p.Pic = p.Pic || png != nil
	p.Text = report
	op.Text = report
	op.Buttons = s.markupLocked(p)
	s.mu.Unlock()
	s.queue(op)
	s.save()
	s.log.Printf("press: Status read again in %dms", s.now().Sub(start).Milliseconds())
	return "Refreshed"
}

// alertButton is a press of the 🔔 under an alert, or of its toggles.
func (s *server) alertButton(c *addon.Context, id, data string) string {
	s.mu.Lock()
	p := s.postByID(id, c.Chat)
	if p == nil {
		s.mu.Unlock()
		return outOfDate
	}
	answer := ""
	switch data {
	case "b":
		p.Bell = true
	case "b:x":
		p.Bell = false
	case "a:1", "a:0":
		on := data == "a:1"
		s.chat(c).setKind(p.Alert, on, s.availableLocked())
		answer = named(p.Alert) + onOff(on) + " in this chat"
	case "s:1", "s:0":
		if c.Group {
			s.mu.Unlock()
			return staleButton
		}
		on := data == "s:1"
		s.chat(c).setLoud(p.Alert, on)
		answer = named(p.Alert) + map[bool]string{true: " now make a sound", false: " no longer make a sound"}[on]
	default:
		s.mu.Unlock()
		return staleButton
	}
	op := addon.Op{Op: "edit", Chat: c.Chat, Post: id, Text: p.Text, OnPress: pressTool, Buttons: s.markupLocked(p)}
	s.mu.Unlock()
	s.queue(op)
	s.save()
	return answer
}

// menuButton is a press of the /alerts menu's buttons.
func (s *server) menuButton(c *addon.Context, id, data string) string {
	s.mu.Lock()
	p := s.postByID(id, c.Chat)
	if p == nil {
		s.mu.Unlock()
		return outOfDate
	}
	avail := s.availableLocked()
	answer := ""
	parts := strings.Split(data, ":")
	switch {
	case data == "v:s" && !c.Group:
		p.Sounds = true
	case data == "v:a":
		p.Sounds = false
	case data == "all:1" || data == "all:0":
		s.chat(c).setAll(data == "all:1")
		answer = "Alerts" + onOff(data == "all:1") + " in this chat"
	case len(parts) == 3 && parts[0] == "k" && slices.Contains(avail, parts[1]) && (parts[2] == "1" || parts[2] == "0"):
		s.chat(c).setKind(parts[1], parts[2] == "1", avail)
		answer = named(parts[1]) + onOff(parts[2] == "1") + " in this chat"
	case len(parts) == 3 && parts[0] == "ks" && !c.Group && slices.Contains(avail, parts[1]) && (parts[2] == "1" || parts[2] == "0"):
		s.chat(c).setLoud(parts[1], parts[2] == "1")
		answer = named(parts[1]) + map[bool]string{true: " now make a sound", false: " no longer make a sound"}[parts[2] == "1"]
	default:
		s.mu.Unlock()
		return staleButton
	}
	p.Text = menuText(s.chats[c.Chat], avail)
	op := addon.Op{Op: "edit", Chat: c.Chat, Post: id, Text: p.Text, OnPress: pressTool, Buttons: s.markupLocked(p)}
	s.mu.Unlock()
	s.queue(op)
	s.save()
	return answer
}

// onOff is " on" or " off".
func onOff(on bool) string {
	if on {
		return " on"
	}
	return " off"
}
