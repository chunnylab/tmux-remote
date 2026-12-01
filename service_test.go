package tmuxremote

import (
	"context"
	"errors"
	"strings"
	"sync"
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
		if reply, handled := s.Handle(ctx, 1, 0, text); handled || reply != "" {
			t.Fatalf("%q: must not be claimed, got %q %v", text, reply, handled)
		}
	}
	if len(ran) != 0 {
		t.Fatalf("unclaimed text ran tmux: %v", ran)
	}

	for _, text := range []string{"/ls", "/tail", "/tail x", "/watch", "/watch x", "/stop", "/say", "/say x hi", "/unlock", "/unlock 123456", "/lock"} {
		reply, handled := s.Handle(ctx, 1, 0, text)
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
	if !strings.Contains(s.Help(), "จะเข้า session ที่ดูอยู่") {
		t.Fatalf("help: %q", s.Help())
	}
}

func TestBoundTopicTypesIntoItsSession(t *testing.T) {
	var mu sync.Mutex
	var calls [][]string
	s := &Service{
		agents: map[string]bool{"claude": true}, cfg: Config{UnlockMinutes: 10},
		Tmux: func(ctx context.Context, argv ...string) (string, error) {
			mu.Lock()
			calls = append(calls, argv)
			mu.Unlock()
			if argv[0] == "display" {
				return "claude\n", nil
			}
			return "", nil
		},
		unlock:  &unlockState{},
		watcher: &watcher{},
		tg:      refusingTelegram{},
	}
	// The watch loop records tmux calls too, so reads take the lock and start from zero.
	typedSince := func() (out []string) {
		mu.Lock()
		defer mu.Unlock()
		for _, c := range calls {
			if c[0] == "send-keys" && c[3] == "-l" {
				out = append(out, c[len(c)-1])
			}
		}
		calls = nil
		return out
	}
	ctx := context.Background()
	if reply, handled := s.Handle(ctx, 1, 20978, "/watch hermes"); !handled || reply != "" {
		t.Fatalf("/watch: got %q %v", reply, handled)
	}

	// Plain text and a session-less /say in the bound topic both go to hermes,
	// and nothing is echoed back into the topic that shows the screen.
	for text, want := range map[string]string{"สวัสดี": "สวัสดี", "/say ลองใหม่": "ลองใหม่", "/say notion คำสั่งเดิม": "คำสั่งเดิม"} {
		typedSince()
		if reply, handled := s.Handle(ctx, 1, 20978, text); !handled || reply != "" {
			t.Fatalf("%q: got %q %v", text, reply, handled)
		}
		if got := typedSince(); len(got) != 1 || got[0] != want {
			t.Fatalf("%q: typed %q, want %q", text, got, want)
		}
	}
	// Outside the binding nothing changes: the host still gets these.
	for _, text := range []string{"สวัสดี", "/brief"} {
		if reply, handled := s.Handle(ctx, 1, 0, text); handled || reply != "" {
			t.Fatalf("main conversation %q: must fall through to the host, got %q %v", text, reply, handled)
		}
	}
	if reply, handled := s.Handle(ctx, 1, 20978, "/brief"); handled || reply != "" {
		t.Fatalf("a command of the host must stay with the host, got %q %v", reply, handled)
	}
	s.watcher.stop()
}
