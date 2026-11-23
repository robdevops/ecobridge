package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/robdevops/ecobridge/internal/ecomcp"
)

// What EcoBridge asks of ecobot-mcp, as ecobot's own bot asks it
// (ecobot's lib/templates.py, lib/status.py, lib/alerts).

// The resources it reads.
const (
	statusURI     = "ecobot://status"
	stationURI    = "ecobot://station"
	alertsURI     = "ecobot://alerts"
	irrigationURI = "irrigation://alerts"
)

// Request _meta keys ecobot-mcp reads, and result _meta keys it writes.
const (
	metaCharts = "ecobot/charts" // the full chart JSON, each with its drawn_by
	asDrawn    = "drawn"         // chart_points: every point, as ecobot's own pictures
)

// command is one of the instant commands: its name, the keyboard key that
// runs it, and the readings its chart is (ecobot's CALLS: summary of those
// readings over the last day, as a chart). Status has no readings: it is
// ecobot://status.
type command struct {
	Name     string
	Key      string
	Readings []string
}

// commands are the instant commands, in the keyboard's order.
var commands = []command{
	{Name: "status", Key: "📋 Status"},
	{Name: "rain", Key: "🌧️ Rain", Readings: []string{"rain"}},
	{Name: "weather", Key: "🌦️ Weather", Readings: []string{"weather"}},
	{Name: "temperature", Key: "📈 Temperature", Readings: []string{"temperature"}},
	{Name: "humidity", Key: "💧 Humidity", Readings: []string{"humidity"}},
	{Name: "air_quality", Key: "🏭 Air Quality", Readings: []string{"air"}},
	{Name: "particulates", Key: "🔬 Particulates", Readings: []string{"pm2.5", "pm10", "pm1"}},
	{Name: "wind", Key: "💨 Wind", Readings: []string{"wind"}},
}

// alertsKey is the keyboard's last key, /alerts.
const alertsKey = "🔔 Alerts"

// periods are the periods a command takes after it (/rain 7d); 1d is the
// default.
var periods = []string{"1d", "7d", "1m", "3m", "1y"}

const defaultPeriod = "1d"

// chartArgs is summary's arguments for a chart of readings over period.
func chartArgs(readings []string, period string) map[string]any {
	return map[string]any{"readings": readings, "period": period, "chart": true}
}

// kind is an alert type: its name in words and the source that sends it
// (ecobot's lib/alerts/kinds.py TYPES), in the order listed.
type kind struct {
	Name, Label, Source string
}

var kinds = []kind{
	{"rain", "rain", "Ecowitt"},
	{"gusts", "gusts", "Ecowitt"},
	{"uv", "UV", "Ecowitt"},
	{"temps", "temperature crossing", "Ecowitt"},
	{"particulates", "particulates", "AirGradient"},
	{"pollen_and_asthma", "pollen & asthma", "Pollen"},
	{"forecast", "forecast changes", "Forecast"},
	{"irrigation_battery", "irrigation battery", "Irrigation"},
	{"irrigation_pause", "irrigation pause", "Irrigation"},
}

// kindWords are the other words /alerts takes for a type.
var kindWords = map[string]string{
	"temperature": "temps", "temp": "temps", "pollen": "pollen_and_asthma", "asthma": "pollen_and_asthma",
	"battery": "irrigation_battery", "pause": "irrigation_pause", "wind": "gusts",
}

// kindOf is the type a word names, or "".
func kindOf(word string) string {
	word = strings.ToLower(word)
	if k, ok := kindWords[word]; ok {
		return k
	}
	for _, k := range kinds {
		if k.Name == word {
			return k.Name
		}
	}
	return ""
}

// label is a type's name in words.
func label(k string) string {
	for _, x := range kinds {
		if x.Name == k {
			return x.Label
		}
	}
	return k
}

// named is "Rain alerts", "UV alerts".
func named(k string) string {
	l := label(k)
	return strings.ToUpper(l[:1]) + l[1:] + " alerts"
}

// drawnBy is the call that drew a chart, as ecobot-mcp states it: replayed
// with another period for a period button, or as it is for 🔄.
type drawnBy struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
	Periods   []periodLabel  `json:"periods,omitempty"`
}

// periodLabel is a period a chart is worth drawing over, and its button's
// label ("7d", "7D").
type periodLabel struct {
	Period string `json:"period"`
	Label  string `json:"label"`
}

// withPeriod is d's arguments with period in place of its own (and any
// start and end taken out).
func (d drawnBy) withPeriod(period string) map[string]any {
	args := map[string]any{}
	for k, v := range d.Arguments {
		if k != "period" && k != "start" && k != "end" {
			args[k] = v
		}
	}
	args["period"] = period
	return args
}

// period is the period d was drawn over, as its arguments say.
func (d drawnBy) period() string {
	p, _ := d.Arguments["period"].(string)
	return p
}

// chart is one chart ecobot-mcp drew: its PNG, title and the call that
// draws it again.
type chart struct {
	PNG     []byte
	Title   string
	DrawnBy *drawnBy
	Caption string // the result's words (its caption, or its answer), the same on each of its charts
}

// refusal is ecobot-mcp's answer when it draws nothing, in words fit for
// the chat: its own refusal ("No rain readings for that period") or ours.
type refusal string

func (r refusal) Error() string { return string(r) }

// The answers when ecobot-mcp can't be asked, or draws no chart.
const (
	serviceDown = "Sorry, I can't reach the weather service right now. Please try again in a minute."
	notDrawn    = "Sorry, I couldn't draw that chart. Please try again in a moment."
)

// draw calls tool with args for its charts, as PNGs ecobot-mcp drew. An
// error is a refusal, its words fit for the chat, or the service
// unreachable (logged by its kind alone, by the caller).
func (s *server) draw(ctx context.Context, tool string, args map[string]any, fetch bool) ([]chart, error) {
	meta := map[string]any{"chart_image": "png", "chart_points": asDrawn}
	if !fetch {
		meta["fetch"] = false
	}
	r, err := s.eco.CallTool(ctx, tool, args, meta)
	if err != nil {
		return nil, err
	}
	var text string
	var pngs [][]byte
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			if text == "" {
				text = c.Text
			}
		case "image":
			if b, err := base64.StdEncoding.DecodeString(c.Data); err == nil {
				pngs = append(pngs, b)
			}
		}
	}
	var out struct {
		Error   string            `json:"error"`
		Charts  []json.RawMessage `json:"charts"`
		Caption string            `json:"caption"`
		Answer  string            `json:"answer"`
	}
	if json.Unmarshal([]byte(text), &out) != nil && !r.IsError {
		return nil, refusal(notDrawn)
	}
	if r.IsError || out.Error != "" {
		return nil, refusal(clamp(strings.TrimSpace(out.Error), 300, notDrawn))
	}
	var full []json.RawMessage
	if raw, ok := r.Meta[metaCharts]; ok {
		json.Unmarshal(raw, &full)
	}
	if len(full) == 0 {
		full = out.Charts
	}
	if len(full) == 0 || len(pngs) != len(full) {
		return nil, refusal(notDrawn)
	}
	caption := strings.TrimSpace(out.Caption)
	if caption == "" {
		caption = strings.TrimSpace(out.Answer)
	}
	caption = clamp(caption, 3000, "")
	charts := make([]chart, 0, len(full))
	for i, raw := range full {
		var c struct {
			Title   string   `json:"title"`
			DrawnBy *drawnBy `json:"drawn_by"`
		}
		json.Unmarshal(raw, &c)
		if c.DrawnBy != nil && (c.DrawnBy.Tool == "" || c.DrawnBy.Arguments == nil) {
			c.DrawnBy = nil
		}
		charts = append(charts, chart{PNG: pngs[i], Title: clamp(strings.TrimSpace(c.Title), 200, "Chart"), DrawnBy: c.DrawnBy, Caption: caption})
	}
	return charts, nil
}

// status is ecobot://status: its report in words, written by ecobot-mcp,
// and the picture of the station's gauges (nil without one).
func (s *server) status(ctx context.Context) (string, []byte, error) {
	contents, err := s.eco.ReadResource(ctx, statusURI)
	if err != nil {
		return "", nil, err
	}
	var report string
	var png []byte
	for _, c := range contents {
		switch {
		case c.Blob != "" && c.MimeType == "image/png":
			png, _ = base64.StdEncoding.DecodeString(c.Blob)
		case c.Text != "":
			var r struct {
				Report string `json:"report"`
			}
			if json.Unmarshal([]byte(c.Text), &r) == nil {
				report = r.Report
			}
		}
	}
	report = strings.TrimSpace(report)
	if report == "" {
		report = "Nothing to report right now."
	}
	return report, png, nil
}

// sources are the sources ecobot-mcp has ("Ecowitt", "AirGradient",
// "Forecast", "Pollen"), from ecobot://station, read again every
// stationAge; nil while it has never been read.
func (s *server) sources(ctx context.Context) []string {
	s.mu.Lock()
	known, at := s.known, s.knownAt
	s.mu.Unlock()
	if !at.IsZero() && s.now().Sub(at) < stationAge {
		return known
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	contents, err := s.eco.ReadResource(ctx, stationURI)
	var st struct {
		Sources map[string]json.RawMessage `json:"sources"`
	}
	if err != nil || len(contents) == 0 || json.Unmarshal([]byte(contents[0].Text), &st) != nil || st.Sources == nil {
		s.mu.Lock()
		s.knownAt = s.now() // tried: not again for a while
		s.mu.Unlock()
		return known
	}
	got := []string{}
	for name := range st.Sources {
		got = append(got, name)
	}
	slices.Sort(got)
	s.mu.Lock()
	s.known, s.knownAt = got, s.now()
	s.mu.Unlock()
	return got
}

// stationAge is how long the sources read are trusted.
const stationAge = 10 * time.Minute

// available are the alert types there are: those of ecobot-mcp's sources
// (all of its types while they are unknown), and irrigation-mcp's when
// ECO_IRRIGATION_MCP_URL is set. It reads ecobot://station if what it
// read is old.
func (s *server) available(ctx context.Context) []string {
	s.sources(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.availableLocked()
}

// availableLocked is available from the sources last read. s.mu is held.
func (s *server) availableLocked() []string {
	var out []string
	for _, k := range kinds {
		switch {
		case k.Source == "Irrigation":
			if s.irrigation != nil {
				out = append(out, k.Name)
			}
		case s.known == nil || slices.Contains(s.known, k.Source):
			out = append(out, k.Name)
		}
	}
	return out
}

// why is what the log says of a failed call: its kind, never the server's
// words, the URL or the token.
func why(err error) string {
	var re *ecomcp.RPCError
	var se *ecomcp.StatusError
	var rf refusal
	switch {
	case errors.As(err, &rf):
		return "refused"
	case errors.As(err, &re):
		return re.Error()
	case errors.As(err, &se):
		return se.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "no answer in time"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return err.Error() // ecomcp's own words, which hold no URL
}

// say is what a chat is told when a call failed: a refusal in its own
// words, else that the service can't be reached.
func say(err error) string {
	var rf refusal
	if errors.As(err, &rf) {
		return string(rf)
	}
	return serviceDown
}
