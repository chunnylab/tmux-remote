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
	// A topic that shows a screen takes plain text as input for that session.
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
		return nil, fmt.Errorf("UNLOCK_MINUTES ต้องเป็น 1-120")
	}
	if cfg.StreamTopicID < 0 {
		return nil, fmt.Errorf("WATCH_TOPIC_ID ต้องเป็นตัวเลขบวก")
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

// Handle runs one command and returns its reply. threadID is the topic the text
// came from, or zero for the main conversation. handled is false when the text
// is not one of this package's commands, so the host can pass the text on.
func (s *Service) Handle(ctx context.Context, chatID, threadID int64, text string) (reply string, handled bool) {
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
		return "หยุดดูแล้ว", true
	case "/say":
		// A bound topic shows the result on screen, so only errors are worth a reply.
		return s.say(ctx, arg, session != ""), true
	case "/unlock":
		return s.unlock.tryUnlock(arg, time.Now(), s.cfg.UnlockMinutes), true
	case "/lock":
		s.unlock.lock()
		return "ล็อกแล้ว การพิมพ์ลง terminal ต้องใช้ /unlock อีกครั้ง", true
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
	return "\n\nใน topic ที่ /watch แสดงจอ ข้อความที่ไม่ขึ้นต้นด้วย / และ /say ที่ไม่ระบุ session จะเข้า session ที่ดูอยู่"
}

// Help returns the command lines for the host's /help.
func (s *Service) Help() string {
	programs := append([]string(nil), s.cfg.AgentPrograms...)
	sort.Strings(programs)
	return "/ls - แสดง tmux session ทั้งหมด\n" +
		"/tail <session> [จำนวนบรรทัด 1-300] - อ่านจอของ session นั้น (ค่าเริ่มต้น 80)\n" +
		"/watch <session> - ดูจอของ session นั้นแบบอัปเดตต่อเนื่อง\n" +
		"/stop - หยุดดู\n" +
		"/say <session> <ข้อความ> - พิมพ์ข้อความลงใน session นั้นแล้ว Enter\n" +
		fmt.Sprintf("  พิมพ์ลง %s ได้เลย ส่วน terminal หรือโปรแกรมอื่นต้องปลดล็อกก่อน\n", strings.Join(programs, ", ")) +
		fmt.Sprintf("/unlock <รหัส 6 หลักจาก authenticator> - อนุญาตให้พิมพ์ลง terminal ได้ %d นาที\n", s.cfg.UnlockMinutes) +
		"/lock - ล็อกกลับทันที" +
		streamNote(s.cfg.StreamTopicID)
}
