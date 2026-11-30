package main

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

func fastWatch(t *testing.T) {
	t.Helper()
	oldEvery, oldIdle, oldMax := watchEvery, watchIdle, watchMax
	t.Cleanup(func() { watchEvery, watchIdle, watchMax = oldEvery, oldIdle, oldMax })
	watchEvery, watchIdle, watchMax = 2*time.Millisecond, 30*time.Millisecond, time.Second
}

func recordApp(a *App, ops *[]string) {
	a.send = func(_ context.Context, _ int64, text string) (int64, error) {
		*ops = append(*ops, "send "+text)
		return 7, nil
	}
	a.edit = func(_ context.Context, _, id int64, text string) error {
		*ops = append(*ops, fmt.Sprintf("edit %d %s", id, text))
		return nil
	}
}

func TestWatchEditsOnlyWhenTheScreenChanges(t *testing.T) {
	fastWatch(t)
	screens := []string{"A", "A", "B", "C"}
	var ops []string
	a := &App{tmux: func(_ context.Context, argv ...string) (string, error) {
		if argv[0] != "capture-pane" || argv[4] != "a440" {
			t.Errorf("unexpected tmux call %v", argv)
		}
		screen := screens[0]
		if len(screens) > 1 {
			screens = screens[1:]
		}
		return screen, nil
	}}
	recordApp(a, &ops)

	a.runWatch(context.Background(), 1, "a440")

	live, stopped := fmt.Sprintf(watchLiveHeader, "a440"), fmt.Sprintf(watchStoppedHeader, "a440")
	want := []string{"send " + live + "A", "edit 7 " + live + "B", "edit 7 " + live + "C", "edit 7 " + stopped + "C"}
	if strings.Join(ops, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(ops, "\n"), strings.Join(want, "\n"))
	}
}

func TestWatchStopEndsTheStream(t *testing.T) {
	fastWatch(t)
	n := 0
	a := &App{tmux: func(_ context.Context, argv ...string) (string, error) {
		n++
		return fmt.Sprint(n), nil
	}}
	edits := make(chan string, 64)
	a.send = func(_ context.Context, _ int64, text string) (int64, error) { return 7, nil }
	a.edit = func(_ context.Context, _, _ int64, text string) error {
		edits <- text
		return nil
	}
	a.watcher = &watcher{}
	done := make(chan struct{})
	a.watcher.start(context.Background(), func(ctx context.Context) {
		defer close(done)
		a.runWatch(ctx, 1, "a440")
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

	a.watcher.stop()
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
	a := &App{tmux: func(_ context.Context, argv ...string) (string, error) {
		return "", fmt.Errorf("tmux error: can't find session: a4")
	}}
	if err := a.watch(context.Background(), 1, "a440.x"); err == nil || !strings.Contains(err.Error(), "/watch <session>") {
		t.Fatalf("malformed name: got %v", err)
	}
	if err := a.watch(context.Background(), 1, "a4"); err == nil || !strings.Contains(err.Error(), "can't find session") {
		t.Fatalf("missing session: got %v", err)
	}
}
