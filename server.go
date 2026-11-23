package main

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robdevops/ecobridge/internal/ecomcp"
	"github.com/robdevops/ecobridge/internal/state"
	"github.com/robdevops/signalbot/addon"
)

// server is EcoBridge: the chats' alert settings, the last alert handled
// of each alert log, the posts whose buttons it answers, and the clients
// of ecobot-mcp (and irrigation-mcp). srv speaks to the bot, and holds the
// outbox it reads.
type server struct {
	cfg        config
	now        func() time.Time
	log        *log.Logger
	doc        *state.Doc
	srv        *addon.Server
	eco        *ecomcp.Client
	irrigation *ecomcp.Client // nil without ECO_IRRIGATION_MCP_URL
	base       context.Context
	bg         sync.WaitGroup // presses still drawing after their answer

	mu      sync.Mutex
	chats   map[string]*settings // by chat pseudonym
	marks   map[string]*mark     // the last alert handled, by log: "ecobot", "irrigation"
	posts   []*post              // the posts with buttons, oldest first, the newest maxPosts
	seen    map[string]time.Time // when each log was last read through, this run
	down    map[string]bool      // each log's last read failed: said once in the log
	drawing map[string]int       // the newest press redrawing each post, by chat and post: an older one's result is dropped
	known   []string             // ecobot-mcp's sources, from ecobot://station
	knownAt time.Time

	saveMu sync.Mutex // one save at a time, so the last one written is the newest
}

// settings are a chat's alert settings, and the keyboard it was last sent.
// A chat with none gets no alerts: it turns them on with /alerts on. With
// All, it gets every type but those Off; else only those On (so a type
// added later stays off for a chat that turned them all off).
type settings struct {
	Group    bool     `json:"group,omitempty"`
	All      bool     `json:"all,omitempty"`
	Off      []string `json:"off,omitempty"`
	On       []string `json:"on,omitempty"`
	Loud     []string `json:"loud,omitempty"`     // the types whose alerts make a sound
	Keyboard string   `json:"keyboard,omitempty"` // the keyboard's version sent, or "hidden"
}

// subscribed reports whether the chat gets alerts of type k.
func (c *settings) subscribed(k string) bool {
	if c == nil {
		return false
	}
	if c.All {
		return !slices.Contains(c.Off, k)
	}
	return slices.Contains(c.On, k)
}

// loud reports whether the chat's alerts of type k make a sound.
func (c *settings) loud(k string) bool { return c != nil && slices.Contains(c.Loud, k) }

// mark is the last alert handled of a log, and that log's identity: a
// log replaced (ids from 1 again) has another.
type mark struct {
	ID       int64  `json:"id"`
	Identity string `json:"identity"`
}

// post is one of EcoBridge's posts with buttons: what it shows, so a press
// can redraw it, kept for its op ID.
type post struct {
	ID     string    `json:"id"`   // the post op's, which a press and an edit name
	Chat   string    `json:"chat"` // its chat's pseudonym
	Group  bool      `json:"group,omitempty"`
	Kind   string    `json:"kind"`             // kindChart, kindStatus, kindAlert or kindMenu
	Text   string    `json:"text,omitempty"`   // what it says, kept as it is when its picture changes
	Call   *drawnBy  `json:"call,omitempty"`   // what draws its chart again
	Alert  string    `json:"alert,omitempty"`  // an alert's type
	Bell   bool      `json:"bell,omitempty"`   // an alert's toggles are open
	Sounds bool      `json:"sounds,omitempty"` // the /alerts menu shows the sound toggles
	Pic    bool      `json:"pic,omitempty"`    // it has a picture, so its text is a caption
	At     time.Time `json:"at"`
}

// The kinds of post.
const (
	kindChart  = "chart"
	kindStatus = "status"
	kindAlert  = "alert"
	kindMenu   = "alerts"
)

// saved is eco.json.
type saved struct {
	Chats  map[string]*settings `json:"chats"`
	Marks  map[string]*mark     `json:"marks"`
	Posts  []*post              `json:"posts"`
	Outbox []addon.Held         `json:"outbox"`
}

// maxPosts is how many posts with buttons are remembered: a press under
// an older one answers that it is out of date. maxChats caps the chats
// kept, as each DM that uses a command keeps its keyboard's version.
const (
	maxPosts = 300
	maxChats = 10000
)

// newServer loads the state saved in cfg.StateDir, with ecobot-mcp at
// cfg.MCPURL over hc.
func newServer(cfg config, now func() time.Time, hc *http.Client, logger *log.Logger) (*server, error) {
	s := &server{
		cfg: cfg, now: now, log: logger,
		doc:     state.Open(cfg.StateDir, "eco"),
		eco:     ecomcp.New("ecobot-mcp", cfg.MCPURL, cfg.Token, hc),
		base:    context.Background(),
		chats:   map[string]*settings{},
		marks:   map[string]*mark{},
		seen:    map[string]time.Time{},
		down:    map[string]bool{},
		drawing: map[string]int{},
	}
	if cfg.IrrigationURL != "" {
		s.irrigation = ecomcp.New("irrigation-mcp", cfg.IrrigationURL, cfg.Token, hc)
	}
	s.srv = addon.New(addon.Config{Name: "ecobridge", Title: "EcoBridge", Version: "1", Tools: s.tools(), Now: now, Changed: s.save})
	var st saved
	if _, err := s.doc.Load(&st); err != nil {
		return nil, err
	}
	for chat, c := range st.Chats {
		if c != nil && validID(chat, "c_") {
			s.chats[chat] = c
		}
	}
	for name, m := range st.Marks {
		if m != nil {
			s.marks[name] = m
		}
	}
	for _, p := range st.Posts {
		if p != nil && p.ID != "" {
			s.posts = append(s.posts, p)
		}
	}
	s.srv.Restore(st.Outbox)
	s.log.Printf("started: %d chats with settings, %d posts with buttons, %d ops held", len(s.chats), len(s.posts), len(st.Outbox))
	if cfg.Token == "" {
		s.log.Printf("ECO_TOKEN is not set: ecobot-mcp will refuse every request unless it asks for no token")
	}
	s.save()
	return s, nil
}

// save writes eco.json, logging a failure; the state stays in memory, and
// the next change tries again.
func (s *server) save() {
	s.saveMu.Lock()
	defer s.saveMu.Unlock()
	s.mu.Lock()
	data, err := json.Marshal(saved{Chats: s.chats, Marks: s.marks, Posts: s.posts, Outbox: s.srv.Outbox()})
	s.mu.Unlock()
	if err == nil {
		err = s.doc.Save(json.RawMessage(data))
	}
	if err != nil {
		s.log.Printf("saving failed: %v", err)
	}
}

// chat is c's settings, made if it has none. s.mu is held.
func (s *server) chat(c *addon.Context) *settings {
	st := s.chats[c.Chat]
	if st == nil {
		if len(s.chats) >= maxChats {
			return &settings{Group: c.Group} // kept for this call alone
		}
		st = &settings{}
		s.chats[c.Chat] = st
	}
	st.Group = c.Group
	return st
}

// remember keeps p for its buttons, forgetting the oldest past maxPosts.
func (s *server) remember(p *post) {
	s.mu.Lock()
	s.posts = append(s.posts, p)
	if over := len(s.posts) - maxPosts; over > 0 {
		s.posts = slices.Delete(s.posts, 0, over)
	}
	s.mu.Unlock()
}

// postByID is the remembered post with op ID id in chat, or nil. s.mu is
// held.
func (s *server) postByID(id, chat string) *post {
	for _, p := range s.posts {
		if p.ID == id && p.Chat == chat {
			return p
		}
	}
	return nil
}

// validID reports whether id is one of signalbot's pseudonyms with prefix
// (c_ or u_).
func validID(id, prefix string) bool {
	rest, ok := strings.CutPrefix(id, prefix)
	if !ok || rest == "" || len(rest) > 100 {
		return false
	}
	for _, c := range rest {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// fromChat reports whether c names a chat.
func fromChat(c *addon.Context) bool { return c != nil && validID(c.Chat, "c_") }

// queueID adds op to the outbox and returns its ID, or "" if the outbox
// refused it (too big), which the log says.
func (s *server) queueID(op addon.Op) string {
	ids, err := s.srv.QueueIDs(op)
	if err != nil || len(ids) != 1 {
		s.log.Printf("an op was refused: %v", err)
		return ""
	}
	return ids[0]
}

// queue adds op to the outbox, logging a refusal.
func (s *server) queue(op addon.Op) {
	if err := s.srv.Queue(op); err != nil {
		s.log.Printf("an op was refused: %v", err)
	}
}

// buttons reports whether the bot's network shows buttons and a keyboard
// (Telegram).
func (s *server) buttons() bool { return s.srv.Buttons() }

// clamp cuts s to max runes, marking a cut with "…"; empty is or.
func clamp(s string, max int, or string) string {
	if s == "" {
		return or
	}
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + "…"
	}
	return s
}
