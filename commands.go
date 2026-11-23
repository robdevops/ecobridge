package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/robdevops/signalbot/addon"
)

// The texts people see.
const (
	noChat      = "EcoBridge works only in a chat."
	keyboardOff = "Buttons hidden. /keyboard brings them back."
	keyboardOn  = "Tap a button below for a chart, or send /rain 7d for a week. /keyboard off hides the buttons."
	keyboardTG  = "The buttons are only in a private chat on Telegram. The commands work anywhere: /status, /rain 7d, /alerts."
)

// pressTool is the tool a press of EcoBridge's buttons calls: the bot's
// alone.
const pressTool = "eco_press"

// argsSchema is a direct command's arguments: the text after it.
var argsSchema = json.RawMessage(`{"type":"object","properties":{"args":{"type":"string"}}}`)

// bot is the visibility of a tool only the bot calls: never offered to
// the model.
var bot = []string{"bot"}

// tools are EcoBridge's tools, all for the bot alone: the instant
// commands, /alerts, /keyboard, and the press of a button.
func (s *server) tools() []addon.Tool {
	var tools []addon.Tool
	for _, c := range commands {
		what := "The /" + c.Name + " command: this chat's " + strings.ReplaceAll(c.Name, "_", " ") + " chart, over 1d, 7d, 1m, 3m or 1y."
		if c.Readings == nil {
			what = "The /status command: the station's gauges and ecobot-mcp's report."
		}
		tools = append(tools, addon.Tool{
			Name: c.Name, Description: what, Schema: argsSchema, Visibility: bot,
			Call: func(ctx context.Context, cc *addon.Context, raw json.RawMessage) (addon.Result, error) {
				var a struct {
					Args string `json:"args"`
				}
				if err := addon.DecodeArgs(raw, &a); err != nil {
					return addon.Result{}, err
				}
				return s.instant(ctx, cc, c, a.Args), nil
			},
		})
	}
	tools = append(tools,
		addon.Tool{
			Name: "alerts", Description: "The /alerts command: show or change this chat's alert settings.", Schema: argsSchema, Visibility: bot,
			Call: func(ctx context.Context, cc *addon.Context, raw json.RawMessage) (addon.Result, error) {
				var a struct {
					Args string `json:"args"`
				}
				if err := addon.DecodeArgs(raw, &a); err != nil {
					return addon.Result{}, err
				}
				return s.alertsCommand(ctx, cc, a.Args), nil
			},
		},
		addon.Tool{
			Name: "keyboard", Description: "The /keyboard command: show or hide the buttons under a private chat's message box (Telegram).", Schema: argsSchema, Visibility: bot,
			Call: func(_ context.Context, cc *addon.Context, raw json.RawMessage) (addon.Result, error) {
				var a struct {
					Args string `json:"args"`
				}
				if err := addon.DecodeArgs(raw, &a); err != nil {
					return addon.Result{}, err
				}
				return s.keyboardCommand(cc, a.Args), nil
			},
		},
		addon.Tool{
			Name: pressTool, Description: "A press of one of EcoBridge's buttons.", Visibility: bot,
			Schema: json.RawMessage(`{"type":"object","properties":{"press":{"type":"string"},"post":{"type":"string"}},"required":["press","post"]}`),
			Call: func(ctx context.Context, cc *addon.Context, raw json.RawMessage) (addon.Result, error) {
				var p addon.Press
				if err := addon.DecodeArgs(raw, &p); err != nil {
					return addon.Result{}, err
				}
				return addon.Text(s.press(ctx, cc, p)), nil
			},
		},
	)
	return tools
}

// usage is what a command with arguments it doesn't take is told.
func usage(c command) string {
	return fmt.Sprintf("Try /%s, or /%s 7d: a period of 1d, 7d, 1m, 3m or 1y.", c.Name, c.Name)
}

// parsePeriod reads a command's argument: a period, or none for 1d.
func parsePeriod(args string) (string, bool) {
	args = strings.ToLower(strings.TrimSpace(args))
	if args == "" {
		return defaultPeriod, true
	}
	for _, p := range periods {
		if args == p {
			return p, true
		}
	}
	return "", false
}

// within is ctx, ended a second before the bot stops waiting for the call.
func within(ctx context.Context, c *addon.Context) (context.Context, context.CancelFunc) {
	if c == nil || c.Deadline == 0 {
		return context.WithTimeout(ctx, 60*time.Second)
	}
	return context.WithDeadline(ctx, time.Unix(c.Deadline, 0).Add(-time.Second))
}

// instant is one of the instant commands: on Telegram, the chart (or
// Status) posted with its buttons, the call answering nothing; elsewhere,
// the answer itself.
func (s *server) instant(ctx context.Context, c *addon.Context, cmd command, args string) addon.Result {
	if !fromChat(c) {
		return addon.Text(noChat)
	}
	period, ok := parsePeriod(args)
	if !ok && cmd.Readings != nil {
		return addon.Text(usage(cmd))
	}
	ctx, cancel := within(ctx, c)
	defer cancel()
	start := s.now()
	s.offerKeyboard(c)
	if cmd.Readings == nil {
		report, png, err := s.status(ctx)
		if err != nil {
			s.log.Printf("/status: %s in %dms", why(err), s.now().Sub(start).Milliseconds())
			return addon.Text(say(err))
		}
		s.log.Printf("/status: ok in %dms, %d chars, %d picture", s.now().Sub(start).Milliseconds(), len(report), btoi(png != nil))
		return s.sendStatus(c, report, png)
	}
	charts, err := s.draw(ctx, "summary", chartArgs(cmd.Readings, period), true)
	if err != nil {
		s.log.Printf("/%s %s: %s in %dms", cmd.Name, period, why(err), s.now().Sub(start).Milliseconds())
		return addon.Text(say(err))
	}
	s.log.Printf("/%s %s: ok in %dms, %d charts", cmd.Name, period, s.now().Sub(start).Milliseconds(), len(charts))
	return s.sendCharts(c, charts)
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// image is a PNG as an op's image.
func image(png []byte) addon.Image {
	return addon.Image{Data: base64.StdEncoding.EncodeToString(png), MimeType: "image/png"}
}

// sendCharts answers with charts, each titled, with the result's caption
// as ecobot sends it: on Telegram, a single one as a post with its period
// buttons; else as the answer, at most two, the rest posted after it, two
// to a post.
func (s *server) sendCharts(c *addon.Context, charts []chart) addon.Result {
	if s.buttons() && len(charts) == 1 && charts[0].DrawnBy != nil {
		ch := charts[0]
		p := &post{Chat: c.Chat, Group: c.Group, Kind: kindChart, Text: fitCaption(chartText(charts)), Call: ch.DrawnBy, At: s.now()}
		if p.ID = s.queueID(addon.Op{Op: "post", Chat: c.Chat, Text: p.Text, Images: []addon.Image{image(ch.PNG)}, Buttons: s.markup(p), OnPress: pressTool}); p.ID != "" {
			s.remember(p)
			s.save()
			return addon.Result{}
		}
	}
	first := charts[:min(len(charts), addon.MaxImages)]
	text := chartText(first)
	if len(first) == 1 {
		text = fitCaption(text)
	}
	r := addon.Text(text)
	for _, ch := range first {
		r.Content = append(r.Content, addon.Content{Type: "image", Data: image(ch.PNG).Data, MimeType: "image/png"})
	}
	for i := len(first); i < len(charts); i += addon.MaxImages {
		rest := charts[i:min(i+addon.MaxImages, len(charts))]
		op := addon.Op{Op: "post", Chat: c.Chat, Silent: true}
		var titles []string
		for _, ch := range rest {
			titles = append(titles, ch.Title)
			op.Images = append(op.Images, image(ch.PNG))
		}
		op.Text = strings.Join(titles, "\n")
		s.queue(op)
	}
	if len(charts) > len(first) {
		s.log.Printf("charts: %d more posted after the answer", len(charts)-len(first))
		s.save()
	}
	return r
}

// sendStatus answers with Status: on Telegram, a post with its 🔄; else
// the answer, the report with the gauges.
func (s *server) sendStatus(c *addon.Context, report string, png []byte) addon.Result {
	if s.buttons() {
		report := fitTo(report, maxMessage) // one message, so it can be edited
		p := &post{Chat: c.Chat, Group: c.Group, Kind: kindStatus, Text: report, At: s.now()}
		op := addon.Op{Op: "post", Chat: c.Chat, Text: report, OnPress: pressTool}
		if png != nil {
			p.Text, p.Pic = fitCaption(report), true
			op.Text, op.Images = p.Text, []addon.Image{image(png)}
		}
		op.Buttons = s.markup(p)
		if p.ID = s.queueID(op); p.ID != "" {
			s.remember(p)
			s.save()
			return addon.Result{}
		}
	}
	r := addon.Text(report)
	if png != nil {
		r.Content = append(r.Content, addon.Content{Type: "image", Data: image(png).Data, MimeType: "image/png"})
	}
	return r
}

// maxCaption is the most a picture's caption may say, in UTF-16 units as
// Telegram counts them, with room for the bot's own: a longer one would go
// as a message of its own, which can't be edited.
const maxCaption = 1000

// maxMessage is the most a post's text without a picture may say, in
// UTF-16 units, with room for the bot's own: a longer one would go as
// several messages, which can't be edited.
const maxMessage = 4000

// fitCaption is text cut to fit a caption: whole lines dropped from the
// end, "…" in their place.
func fitCaption(text string) string { return fitTo(text, maxCaption) }

// fitTo is text cut to at most limit UTF-16 units: whole lines dropped
// from the end, "…" in their place.
func fitTo(text string, limit int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	for n := len(lines); n > 0; n-- {
		t := strings.Join(lines[:n], "\n")
		if n < len(lines) {
			t += "\n…"
		}
		if utf16Len(t) <= limit {
			return t
		}
	}
	r := []rune(text)
	for len(utf16.Encode(r)) > limit-1 {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// utf16Len is t's length as Telegram counts it.
func utf16Len(t string) int { return len(utf16.Encode([]rune(t))) }

// chartText is the words of charts as ecobot gives them: their titles,
// then the result's caption.
func chartText(charts []chart) string {
	var titles []string
	for _, ch := range charts {
		titles = append(titles, ch.Title)
	}
	text := strings.Join(titles, "\n")
	if len(charts) > 0 && charts[0].Caption != "" {
		text += "\n\n" + charts[0].Caption
	}
	return text
}

// keyboard is the reply keyboard of a private chat on Telegram: a key for
// each instant command, and Alerts.
func keyboard() [][]addon.Key {
	var keys []addon.Key
	for _, c := range commands {
		keys = append(keys, addon.Key{Label: c.Key, Command: "/" + c.Name})
	}
	keys = append(keys, addon.Key{Label: alertsKey, Command: "/alerts"})
	var rows [][]addon.Key
	for i := 0; i < len(keys); i += 3 {
		rows = append(rows, keys[i:min(i+3, len(keys))])
	}
	return rows
}

// keyboardVersion changes whenever the keys do, so a chat sent an older
// keyboard gets the new one with its next command.
var keyboardVersion = func() string {
	h := fnv.New32a()
	for _, row := range keyboard() {
		for _, k := range row {
			h.Write([]byte(k.Label + "\x00" + k.Command + "\x00"))
		}
	}
	return fmt.Sprintf("%08x", h.Sum32())
}()

// offerKeyboard posts the keyboard to a private chat on Telegram that
// hasn't the current one, unless it hid it.
func (s *server) offerKeyboard(c *addon.Context) {
	if !s.buttons() || c.Group {
		return
	}
	s.mu.Lock()
	st := s.chat(c)
	stale := st.Keyboard != keyboardVersion && st.Keyboard != "hidden"
	s.mu.Unlock()
	if stale {
		s.sendKeyboard(c)
	}
}

// sendKeyboard posts the keyboard, and keeps its version.
func (s *server) sendKeyboard(c *addon.Context) {
	if s.queueID(addon.Op{Op: "post", Chat: c.Chat, Text: keyboardOn, Keyboard: keyboard()}) == "" {
		return
	}
	s.mu.Lock()
	s.chat(c).Keyboard = keyboardVersion
	s.mu.Unlock()
	s.save()
}

// keyboardCommand is /keyboard: on (or nothing) shows the buttons, off
// hides them.
func (s *server) keyboardCommand(c *addon.Context, args string) addon.Result {
	if !fromChat(c) {
		return addon.Text(noChat)
	}
	if !s.buttons() || c.Group {
		return addon.Text(keyboardTG)
	}
	switch strings.ToLower(strings.TrimSpace(args)) {
	case "", "on", "show":
		s.sendKeyboard(c)
	case "off", "hide":
		if s.queueID(addon.Op{Op: "post", Chat: c.Chat, Text: keyboardOff, RemoveKeyboard: true}) != "" {
			s.mu.Lock()
			s.chat(c).Keyboard = "hidden"
			s.mu.Unlock()
			s.save()
		}
	default:
		return addon.Text("Try /keyboard or /keyboard off.")
	}
	return addon.Result{}
}
