package tmuxremote

import (
	"context"
	"errors"
	"fmt"
	"log"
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
// only when the screen changed.
var (
	watchEvery = 2 * time.Second
	watchIdle  = 60 * time.Second
	watchMax   = 10 * time.Minute
)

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
func (s *Service) watch(ctx context.Context, chatID int64, arg string) error {
	name := strings.TrimSpace(arg)
	if !tmuxSessionRe.MatchString(name) {
		return errors.New("ใช้แบบนี้: /watch <session>")
	}
	if _, err := s.Tmux(ctx, "has-session", "-t", "="+name); err != nil {
		return err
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

	started := time.Now()
	screen, err := snapshot()
	if err != nil {
		s.tg.Send(ctx, chatID, s.cfg.StreamTopicID, err.Error())
		return
	}
	messageID, err := s.tg.Send(ctx, chatID, s.cfg.StreamTopicID, live+screen)
	if err != nil {
		log.Printf("/watch send session=%s topic=%d error: %v", name, s.cfg.StreamTopicID, err)
		return
	}
	defer func() {
		// ctx is cancelled by now, so the final edit needs its own. It marks the
		// message as finished: nothing will change it again.
		if err := s.tg.Edit(context.Background(), chatID, messageID, stopped+screen); err != nil {
			log.Printf("/watch final edit session=%s error: %v", name, err)
		}
	}()

	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()
	changed := started
	for fails := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if time.Since(changed) > watchIdle || time.Since(started) > watchMax {
			return
		}
		next, err := snapshot()
		if err == nil && next != screen {
			err = s.tg.Edit(ctx, chatID, messageID, live+next)
			if err == nil {
				screen, changed = next, time.Now()
			}
		}
		// Five failed ticks in a row means Telegram or tmux is not coming back.
		if err != nil {
			log.Printf("/watch session=%s error: %v", name, err)
			if fails++; fails >= 5 {
				return
			}
		}
	}
}
