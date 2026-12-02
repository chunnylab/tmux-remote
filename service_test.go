package tmuxremote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// refusingTelegram fails every call: nothing in these tests may reach Telegram.
type refusingTelegram struct{}

func (refusingTelegram) Send(context.Context, int64, int64, string) (int64, error) {
	return 0, errors.New("test must not send to Telegram")
}

func (refusingTelegram) Edit(context.Context, int64, int64, string) error {
	return errors.New("test must not edit on Telegram")
}

func (refusingTelegram) Delete(context.Context, int64, int64) error {
	return errors.New("test must not delete on Telegram")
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
	for _, text := range []string{"archive promo emails", "/brief", "/status", "/logs", "/stopx", "/sayx a440 hi"} {
		if reply, handled := s.Handle(ctx, Message{ChatID: 1, Text: text}); handled || reply != "" {
			t.Fatalf("%q: must not be claimed, got %q %v", text, reply, handled)
		}
	}
	if len(ran) != 0 {
		t.Fatalf("unclaimed text ran tmux: %v", ran)
	}

	for _, text := range []string{"/ls", "/tail", "/tail x", "/watch", "/watch x", "/stop", "/say", "/say x hi", "/unlock", "/unlock 123456", "/lock"} {
		reply, handled := s.Handle(ctx, Message{ChatID: 1, Text: text})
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
	if !strings.Contains(s.Help(), "go to the active session") {
		t.Fatalf("help: %q", s.Help())
	}
}

// topicTelegram keeps a watch alive and records what it was asked to delete.
// topicTelegram keeps a watch alive and records what it is asked to do.
type topicTelegram struct {
	mu      sync.Mutex
	deleted []int64
	edits   chan string
}

func (tg *topicTelegram) Send(context.Context, int64, int64, string) (int64, error) {
	return 7, nil
}

func (tg *topicTelegram) Edit(_ context.Context, _, _ int64, text string) error {
	tg.edits <- text
	return nil
}

func (tg *topicTelegram) Delete(_ context.Context, _, id int64) error {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	tg.deleted = append(tg.deleted, id)
	return nil
}

func (tg *topicTelegram) deletedSoFar() string {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	return fmt.Sprint(tg.deleted)
}

func TestBoundTopicTypesIntoItsSession(t *testing.T) {
	base, _ := fakeTmux("claude")
	var mu sync.Mutex
	var calls [][]string
	tg := &topicTelegram{edits: make(chan string, 64)}
	s := &Service{
		agents: map[string]bool{"claude": true}, cfg: Config{UnlockMinutes: 10},
		Tmux: func(ctx context.Context, argv ...string) (string, error) {
			mu.Lock()
			calls = append(calls, argv)
			mu.Unlock()
			if argv[0] == "capture-pane" {
				return "", nil
			}
			return base(ctx, argv...)
		},
		unlock:  &unlockState{},
		watcher: &watcher{},
		tg:      tg,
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
	in := func(topic, id int64, text string) (string, bool) {
		return s.Handle(ctx, Message{ChatID: 1, TopicID: topic, ID: id, Text: text})
	}
	if reply, handled := in(20978, 55, "/watch hermes"); !handled || reply != "" {
		t.Fatalf("/watch: got %q %v", reply, handled)
	}

	// Plain text and a session-less /say in the topic on air both go to hermes.
	// Nothing is echoed back and the typed messages are deleted, so the screen
	// stays the last message.
	for _, c := range []struct {
		id         int64
		text, want string
	}{
		{56, "hello", "hello"}, {57, "/say retry! now", "retry! now"}, {58, "/say notion previous command", "previous command"},
	} {
		text, want := c.text, c.want
		typedSince()
		if reply, handled := in(20978, c.id, text); !handled || reply != "" {
			t.Fatalf("%q: got %q %v", text, reply, handled)
		}
		if got := typedSince(); len(got) != 1 || got[0] != want {
			t.Fatalf("%q: typed %q, want %q", text, got, want)
		}
	}
	if got := tg.deletedSoFar(); got != "[55 56 57 58]" {
		t.Fatalf("typed messages must be deleted, got %s", got)
	}

	// Once the screen is off, typing still goes to the session but is kept and answered.
	if reply, handled := in(20978, 59, "/stop"); !handled || !strings.HasPrefix(reply, "stopped watching") {
		t.Fatalf("/stop: got %q %v", reply, handled)
	}
	if got := tg.deletedSoFar(); got != "[55 56 57 58]" {
		t.Fatalf("/stop must end the deletion, got %s", got)
	}
	// The final edit is the last thing the watch does; no test may touch the
	// package's timing variables while it still runs.
	for last := ""; !strings.HasPrefix(last, "⏹"); {
		select {
		case last = <-tg.edits:
		case <-time.After(2 * time.Second):
			t.Fatal("the watch did not end after /stop")
		}
	}
	if reply, handled := in(20978, 60, "hello again"); !handled || !strings.HasPrefix(reply, "sent") {
		t.Fatalf("after /stop: got %q %v", reply, handled)
	}

	// Outside the topic nothing changes: the host still gets these.
	for _, text := range []string{"hello", "/brief"} {
		if reply, handled := in(0, 61, text); handled || reply != "" {
			t.Fatalf("main conversation %q: must fall through to the host, got %q %v", text, reply, handled)
		}
	}
	if reply, handled := in(20978, 62, "/brief"); handled || reply != "" {
		t.Fatalf("a command of the host must stay with the host, got %q %v", reply, handled)
	}
	if got := tg.deletedSoFar(); got != "[55 56 57 58]" {
		t.Fatalf("got %s", got)
	}
}
