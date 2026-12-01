package tmuxremote

import (
	"context"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	watchLiveHeader    = "▶ กำลังดู %s (หยุดด้วย /stop)\n\n"
	watchStoppedHeader = "⏹ หยุดดู %s แล้ว\n\n"
)

// Telegram has no streaming for bots: a watch edits one message in place. The
// API documents no edit rate, so this stays at one edit every two seconds and
// only when the screen changed. A watch runs until /stop or the next /watch.
var (
	watchEvery  = 2 * time.Second
	watchGiveUp = 5 * time.Minute // of failed ticks in a row, tmux or Telegram
	watchSecond = time.Second     // the unit of retry_after
)

// Telegram answers 429 with the number of seconds to wait inside the body.
var retryAfterRe = regexp.MustCompile(`"retry_after":(\d+)`)

// call runs one Telegram request, waiting out the 429 it names. Other errors
// and a third 429 are returned to the caller.
func (s *Service) call(ctx context.Context, do func() error) error {
	for tries := 0; ; tries++ {
		err := do()
		n, ok := retryAfter(err)
		if err == nil || !ok || tries == 2 {
			return err
		}
		wait := time.Duration(n+1) * watchSecond
		log.Printf("/watch: Telegram asks to wait %s", wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func retryAfter(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	if m := retryAfterRe.FindStringSubmatch(err.Error()); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n, true
		}
	}
	return 0, false
}

// watcher owns the single running watch. Starting a new one replaces the old.
type watcher struct {
	mu     sync.Mutex
	cancel context.CancelFunc
}

func (w *watcher) start(parent context.Context, run func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(parent)
	w.mu.Lock()
	old := w.cancel
	w.cancel = cancel
	w.mu.Unlock()
	if old != nil {
		old()
	}
	go func() {
		defer cancel()
		run(ctx)
	}()
}

func (w *watcher) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		w.cancel()
		w.cancel = nil
	}
}

// watch streams a pane into one Telegram message that is edited in place.
func (s *Service) watch(ctx context.Context, chatID, threadID int64, arg string) error {
	name := strings.TrimSpace(arg)
	if !tmuxSessionRe.MatchString(name) {
		return errors.New("ใช้แบบนี้: /watch <session>")
	}
	if _, err := s.Tmux(ctx, "has-session", "-t", "="+name); err != nil {
		return err
	}
	// Text typed where the screen is shown belongs to this session from now on.
	if topic := s.cfg.StreamTopicID; topic != 0 || threadID != 0 {
		s.bind(max(topic, threadID), name)
	}
	log.Printf("/watch session=%s", name)
	s.watcher.start(ctx, func(ctx context.Context) { s.runWatch(ctx, chatID, name) })
	return nil
}

func (s *Service) runWatch(ctx context.Context, chatID int64, name string) {
	live, stopped := fmt.Sprintf(watchLiveHeader, name), fmt.Sprintf(watchStoppedHeader, name)
	snapshot := func() (string, error) {
		out, err := s.Tmux(ctx, "capture-pane", "-p", "-q", "-t", name, "-S", "-40")
		if err != nil {
			return "", err
		}
		return tidyPane(out, 3800), nil
	}

	screen, err := snapshot()
	if err != nil {
		s.tg.Send(ctx, chatID, s.cfg.StreamTopicID, err.Error())
		return
	}
	var messageID int64
	err = s.call(ctx, func() error {
		var err error
		messageID, err = s.tg.Send(ctx, chatID, s.cfg.StreamTopicID, live+screen)
		return err
	})
	if err != nil {
		log.Printf("/watch send session=%s topic=%d error: %v", name, s.cfg.StreamTopicID, err)
		return
	}
	defer func() {
		// ctx is cancelled by now, so the final edit needs its own. It marks the
		// message as finished: nothing will change it again.
		err := s.call(context.Background(), func() error {
			return s.tg.Edit(context.Background(), chatID, messageID, stopped+screen)
		})
		if err != nil {
			log.Printf("/watch final edit session=%s error: %v", name, err)
		}
	}()

	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()
	var failedSince time.Time // start of the current run of failed ticks
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		next, err := snapshot()
		if err == nil && next != screen {
			err = s.call(ctx, func() error { return s.tg.Edit(ctx, chatID, messageID, live+next) })
		}
		if err == nil {
			screen, failedSince = next, time.Time{}
			continue
		}
		log.Printf("/watch session=%s error: %v", name, err)
		// tmux or Telegram has to be down for a while before a watch gives up.
		if failedSince.IsZero() {
			failedSince = time.Now()
		}
		if !failedSince.Add(watchGiveUp).After(time.Now()) {
			return
		}
	}
}
