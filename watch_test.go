package tmuxremote

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func fastWatch(t *testing.T) {
	t.Helper()
	oldEvery, oldGiveUp, oldSecond := watchEvery, watchGiveUp, watchSecond
	t.Cleanup(func() { watchEvery, watchGiveUp, watchSecond = oldEvery, oldGiveUp, oldSecond })
	watchEvery, watchGiveUp, watchSecond = 2*time.Millisecond, 40*time.Millisecond, time.Millisecond
}

// listTelegram records every send and edit in place of the Telegram API.
type listTelegram struct{ ops *[]string }

func (tg listTelegram) Send(_ context.Context, _, threadID int64, text string) (int64, error) {
	*tg.ops = append(*tg.ops, fmt.Sprintf("send %d %s", threadID, text))
	return 7, nil
}

func (tg listTelegram) Edit(_ context.Context, _, id int64, text string) error {
	*tg.ops = append(*tg.ops, fmt.Sprintf("edit %d %s", id, text))
	return nil
}

// rateLimitedTelegram answers the first `left` edits with Telegram's 429 body.
type rateLimitedTelegram struct {
	listTelegram
	left int
}

func (tg *rateLimitedTelegram) Edit(ctx context.Context, _, id int64, text string) error {
	if tg.left > 0 {
		tg.left--
		return errors.New(`telegram editMessageText HTTP 429: {"ok":false,"parameters":{"retry_after":3}}`)
	}
	return tg.listTelegram.Edit(ctx, 0, id, text)
}

func TestWatchRunsUntilStopped(t *testing.T) {
	fastWatch(t)
	screens := []string{"A", "A", "B", "C"}
	var ops []string
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Service{
		cfg: Config{StreamTopicID: 20978},
		tg:  &rateLimitedTelegram{listTelegram{&ops}, 1},
		Tmux: func(_ context.Context, argv ...string) (string, error) {
			if argv[0] != "capture-pane" || argv[4] != "a440" {
				t.Errorf("unexpected tmux call %v", argv)
			}
			screen := screens[0]
			if len(screens) > 1 {
				screens = screens[1:]
			} else {
				cancel() // stands in for /stop once the screen has settled on C
			}
			return screen, nil
		},
	}

	s.runWatch(ctx, 1, "a440")

	live, stopped := fmt.Sprintf(watchLiveHeader, "a440"), fmt.Sprintf(watchStoppedHeader, "a440")
	want := []string{"send 20978 " + live + "A", "edit 7 " + live + "B", "edit 7 " + live + "C", "edit 7 " + stopped + "C"}
	if strings.Join(ops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(ops, "\n"), strings.Join(want, "\n"))
	}
}

func TestWatchGivesUpOnlyAfterFailuresLast(t *testing.T) {
	fastWatch(t)
	var ops []string
	fails := 0
	s := &Service{
		tg: &rateLimitedTelegram{listTelegram{&ops}, 0},
		Tmux: func(_ context.Context, argv ...string) (string, error) {
			if argv[4] == "a440" && fails > 0 {
				fails++
				return "", errors.New("tmux error: can't find session: a440")
			}
			fails = 1
			return "A", nil
		},
	}

	s.runWatch(context.Background(), 1, "a440")

	if len(ops) != 2 || !strings.HasPrefix(ops[1], "edit 7 "+fmt.Sprintf(watchStoppedHeader, "a440")) {
		t.Fatalf("a dead session must still end with a stopped message, got %q", ops)
	}
	if fails <= 6 {
		t.Fatalf("a short outage must not end the watch, it stopped after %d failed ticks", fails)
	}
}

// channelTelegram reports each edited text on a channel.
type channelTelegram struct{ edits chan string }

func (tg channelTelegram) Send(context.Context, int64, int64, string) (int64, error) {
	return 7, nil
}

func (tg channelTelegram) Edit(_ context.Context, _, _ int64, text string) error {
	tg.edits <- text
	return nil
}

func TestWatchStopEndsTheStream(t *testing.T) {
	fastWatch(t)
	n := 0
	edits := make(chan string, 64)
	s := &Service{
		tg:      channelTelegram{edits},
		watcher: &watcher{},
		Tmux: func(_ context.Context, argv ...string) (string, error) {
			n++
			return fmt.Sprint(n), nil
		},
	}
	done := make(chan struct{})
	s.watcher.start(context.Background(), func(ctx context.Context) {
		defer close(done)
		s.runWatch(ctx, 1, "a440")
	})

	deadline := time.After(2 * time.Second)
	var last string
	for i := 0; i < 3; i++ { // two live edits, then the final one
		select {
		case last = <-edits:
		case <-deadline:
			t.Fatal("watch did not edit the message")
		}
	}
	if !strings.HasPrefix(last, fmt.Sprintf(watchLiveHeader, "a440")) {
		t.Fatalf("edits before /stop must be marked live, got %q", last)
	}

	s.watcher.stop()
	<-done
	select {
	case last = <-edits:
	case <-time.After(time.Second):
		t.Fatal("the last edit must mark the message as stopped")
	}
	if !strings.HasPrefix(last, fmt.Sprintf(watchStoppedHeader, "a440")) {
		t.Fatalf("got %q", last)
	}
	select {
	case text := <-edits:
		t.Fatalf("no edit may follow /stop, got %q", text)
	case <-time.After(20 * time.Millisecond):
	}
}

func TestWatchRejectsBadSession(t *testing.T) {
	s := &Service{Tmux: func(_ context.Context, argv ...string) (string, error) {
		return "", fmt.Errorf("tmux error: can't find session: a4")
	}}
	if err := s.watch(context.Background(), 1, 0, "a440.x"); err == nil || !strings.Contains(err.Error(), "/watch <session>") {
		t.Fatalf("malformed name: got %v", err)
	}
	if err := s.watch(context.Background(), 1, 0, "a4"); err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Fatalf("missing session: got %v", err)
	}
}
