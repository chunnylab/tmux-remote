package tmuxremote

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// refusingTelegram fails every call: nothing in these tests may reach Telegram.
type refusingTelegram struct{}

func (refusingTelegram) Send(context.Context, int64, int64, string) (int64, error) {
	return 0, errors.New("test must not send to Telegram")
}

func (refusingTelegram) Edit(context.Context, int64, int64, string) error {
	return errors.New("test must not edit on Telegram")
}

func TestNewValidatesConfig(t *testing.T) {
	s, err := New(Config{}, refusingTelegram{})
	if err != nil {
		t.Fatal(err)
	}
	if !s.agents["claude"] || len(s.agents) != 1 || s.cfg.UnlockMinutes != 10 || len(s.unlock.secret) != 0 {
		t.Fatalf("defaults: agents=%v minutes=%d", s.agents, s.cfg.UnlockMinutes)
	}
	if s.Tmux == nil {
		t.Fatal("Tmux must default to the real tmux runner")
	}
	for name, cfg := range map[string]Config{
		"minutes too many":  {UnlockMinutes: 121},
		"minutes negative":  {UnlockMinutes: -1},
		"secret not base32": {TOTPSecret: "not base32!!"},
		"secret too short":  {TOTPSecret: "GEZDGNBV"},
		"topic negative":    {StreamTopicID: -1},
	} {
		if _, err := New(cfg, refusingTelegram{}); err == nil {
			t.Fatalf("%s: want error", name)
		}
	}
}

func TestHandleClaimsOnlyItsOwnCommands(t *testing.T) {
	var ran [][]string
	s, err := New(Config{AgentPrograms: []string{"agy", "claude"}, TOTPSecret: "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"}, refusingTelegram{})
	if err != nil {
		t.Fatal(err)
	}
	s.Tmux = func(_ context.Context, argv ...string) (string, error) {
		ran = append(ran, argv)
		return "", errors.New("tmux error: can't find session: x")
	}
	ctx := context.Background()

	// Text that is not a command of this package must fall through to the host.
	for _, text := range []string{"archive เมลโปรโมชัน", "/brief", "/status", "/logs", "/stopx", "/sayx a440 hi"} {
		if reply, handled := s.Handle(ctx, 1, text); handled || reply != "" {
			t.Fatalf("%q: must not be claimed, got %q %v", text, reply, handled)
		}
	}
	if len(ran) != 0 {
		t.Fatalf("unclaimed text ran tmux: %v", ran)
	}

	for _, text := range []string{"/ls", "/tail", "/tail x", "/watch", "/watch x", "/stop", "/say", "/say x hi", "/unlock", "/unlock 123456", "/lock"} {
		reply, handled := s.Handle(ctx, 1, text)
		if !handled || reply == "" {
			t.Fatalf("%q: must be claimed with a reply, got %q %v", text, reply, handled)
		}
	}
	if strings.Contains(s.Help(), "monitor") {
		t.Fatalf("help must not mention a topic when none is set: %q", s.Help())
	}
	if !strings.Contains(s.Help(), "agy, claude") || !strings.Contains(s.Help(), "/watch <session>") {
		t.Fatalf("help: %q", s.Help())
	}
}

func TestHelpPointsToTheStreamTopic(t *testing.T) {
	s, err := New(Config{StreamTopicID: 20978}, refusingTelegram{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(s.Help(), "topic \"monitor\"") {
		t.Fatalf("help: %q", s.Help())
	}
}
