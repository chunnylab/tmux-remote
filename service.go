// Package tmuxremote reads and types into local tmux sessions on behalf of one
// Telegram chat, so a phone can follow up work running in Claude Code.
//
// It is a library, not a program: one process must own a Telegram bot token,
// so the host that polls Telegram passes it the commands. Nothing here calls
// an AI. Each command maps to fixed tmux steps.
package tmuxremote

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"
)

// Telegram is the small part of the Telegram Bot API /watch needs.
type Telegram interface {
	// Send posts one message and returns its ID. A non-zero threadID sends it
	// into that topic of the chat instead of the main conversation.
	Send(ctx context.Context, chatID, threadID int64, text string) (int64, error)
	// Edit replaces the text of a message the bot sent.
	Edit(ctx context.Context, chatID, messageID int64, text string) error
	// Delete removes a message of the chat, one the user sent above all.
	Delete(ctx context.Context, chatID, messageID int64) error
}

// Config is given by the host, usually from its .env.
type Config struct {
	// AgentPrograms may be typed into without an unlock. Empty means claude.
	AgentPrograms []string
	// UnlockMinutes is how long one /unlock lasts. Zero means 10.
	UnlockMinutes int
	// TOTPSecret is the Base32 key of the user's authenticator. Empty disables /unlock.
	TOTPSecret string
	// StreamTopicID is the topic /watch posts into. Zero means the main conversation.
	// While a screen shows in a topic, plain text there is typed into the session
	// and the typed message is deleted, so the screen stays the last message.
	StreamTopicID int64
}

// Service handles the tmux commands of one Telegram bot.
type Service struct {
	cfg     Config
	agents  map[string]bool
	tg      Telegram
	unlock  *unlockState
	watcher *watcher

	mu    sync.Mutex
	bound map[int64]string // topic -> the session /watch last showed there

	// Tmux runs one tmux command and returns its output. Tests replace it.
	Tmux func(ctx context.Context, argv ...string) (string, error)
}

// New validates the config and returns a ready service.
func New(cfg Config, tg Telegram) (*Service, error) {
	if len(cfg.AgentPrograms) == 0 {
		cfg.AgentPrograms = []string{"claude"}
	}
	if cfg.UnlockMinutes == 0 {
		cfg.UnlockMinutes = 10
	}
	if cfg.UnlockMinutes < 1 || cfg.UnlockMinutes > 120 {
		return nil, fmt.Errorf("UNLOCK_MINUTES must be 1-120")
	}
	if cfg.StreamTopicID < 0 {
		return nil, fmt.Errorf("WATCH_TOPIC_ID must be a positive number")
	}
	secret, err := parseTOTPSecret(cfg.TOTPSecret)
	if err != nil {
		return nil, err
	}
	agents := make(map[string]bool, len(cfg.AgentPrograms))
	for _, p := range cfg.AgentPrograms {
		agents[p] = true
	}
	return &Service{
		cfg:     cfg,
		agents:  agents,
		tg:      tg,
		unlock:  &unlockState{secret: secret},
		bound:   map[int64]string{},
		watcher: &watcher{},
		Tmux:    TmuxOut,
	}, nil
}

// Message is one text message the host received from the chat.
type Message struct {
	ChatID int64
	// TopicID is the topic the message came from. Zero is the main conversation.
	TopicID int64
	// ID is the message ID Telegram gave it, or zero when it cannot be deleted.
	ID   int64
	Text string
}

// Handle runs one command and returns its reply. handled is false when the text
// is not one of this package's commands, so the host can pass the text on.
func (s *Service) Handle(ctx context.Context, m Message) (reply string, handled bool) {
	reply, handled = s.command(ctx, m.ChatID, m.TopicID, m.Text, s.watcher.onAir(m.TopicID))
	// While a screen shows in a topic it stays the last message: what the user
	// typed there is on the pane already, so it would only push the screen up.
	if handled && m.ID != 0 && s.watcher.onAir(m.TopicID) {
		if err := s.tg.Delete(ctx, m.ChatID, m.ID); err != nil {
			log.Printf("/delete message=%d error: %v", m.ID, err)
		}
	}
	return
}

func (s *Service) command(ctx context.Context, chatID, threadID int64, text string, live bool) (reply string, handled bool) {
	text = strings.TrimSpace(text)
	cmd, arg, _ := strings.Cut(text, " ")
	session := s.binding(threadID)
	switch {
	// Inside a topic that /watch bound, typing goes to that session without
	// naming it every time. Commands still start with a slash.
	case session != "" && !strings.HasPrefix(text, "/"):
		cmd, arg = "/say", session+" "+text
	case cmd == "/say" && session != "":
		if _, _, err := parseSay(arg); err != nil {
			arg = session + " " + arg
		}
	}
	switch cmd {
	case "/ls":
		return s.ls(ctx), true
	case "/tail":
		return s.tail(ctx, arg), true
	case "/watch":
		if err := s.watch(ctx, chatID, threadID, arg); err != nil {
			return err.Error(), true
		}
		return "", true
	case "/stop":
		s.watcher.stop()
		return "stopped watching", true
	case "/say":
		// A topic that shows the screen needs no confirmation: the result is on it.
		return s.say(ctx, arg, live), true
	case "/unlock":
		return s.unlock.tryUnlock(arg, time.Now(), s.cfg.UnlockMinutes), true
	case "/lock":
		s.unlock.lock()
		return "locked; terminal input requires /unlock again", true
	}
	return "", false
}

// binding is the session /watch last bound to a topic, or "" when there is none.
func (s *Service) binding(topic int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bound[topic]
}

func (s *Service) bind(topic int64, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bound == nil {
		s.bound = map[int64]string{}
	}
	s.bound[topic] = name
}

// streamNote tells where /watch shows the screen and where typing goes when a topic is set up.
func streamNote(topicID int64) string {
	if topicID == 0 {
		return ""
	}
	return "\n\nInside the topic where /watch shows the screen, plain text without / and /say without a session go to the active session, and the bot deletes your sent messages so the screen stays at the bottom."
}

// Help returns the command lines for the host's /help.
func (s *Service) Help() string {
	programs := append([]string(nil), s.cfg.AgentPrograms...)
	sort.Strings(programs)
	return "/ls - list all tmux sessions\n" +
		"/tail <session> [lines 1-300] - capture the screen of a session (default 80)\n" +
		"/watch <session> - stream a session screen continuously\n" +
		"/stop - stop watching\n" +
		"/say <session> <message> - type a message into a session and press Enter\n" +
		fmt.Sprintf("  %s can be typed into directly; shells and other programs require /unlock first\n", strings.Join(programs, ", ")) +
		fmt.Sprintf("/unlock <6-digit authenticator code> - allow typing into terminal panes for %d minutes\n", s.cfg.UnlockMinutes) +
		"/lock - lock terminal input immediately" +
		streamNote(s.cfg.StreamTopicID)
}
