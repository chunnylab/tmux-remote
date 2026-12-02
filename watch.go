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
	watchLiveHeader    = "▶ Watching %s (send /stop to stop)\n\n"
	watchStoppedHeader = "⏹ Stopped watching %s\n\n"
)

// Telegram has no streaming for bots: a watch edits one message in place. The
// API documents no edit rate, and the limit is not steady: on 2026-12-01 one
// edit every two seconds hit 429 after 291 s, 291 s and 501 s in three runs,
// with waits of 21 s to 101 s, and did not hit it in two runs of 9 and 22
// minutes. A watch therefore edits only when the content of the pane moved,
// waits out each 429 and edits more slowly after one. It runs until /stop or
// the next /watch.
var (
	watchEvery     = 2 * time.Second
	watchSlowest   = 10 * time.Second // edit interval after repeated 429s
	watchCalm      = 30 * time.Minute // without a 429, after which the interval eases back
	watchHeartbeat = 30 * time.Second // refresh of a screen whose only changes are animation
	watchGiveUp    = 5 * time.Minute  // of failed ticks in a row, tmux or Telegram
	watchSecond    = time.Second      // the unit of retry_after
)

// Telegram answers 429 with the number of seconds to wait inside the body.
var retryAfterRe = regexp.MustCompile(`"retry_after":(\d+)`)

// Claude Code redraws its status line (spinner, elapsed time, token count)
// several times a second and blinks a marker in front of the running tool.
// quiet removes both, so two captures that differ only in animation compare
// equal.
var (
	statusLineRe = regexp.MustCompile(`(?m)^[^\pL\pN\s]{1,3} \pL[^\n]*… \([^\n]*\ds[^\n]*\)$`)
	blinkRe      = regexp.MustCompile(`(?m)^[ ●\t]+`)
)

func quiet(screen string) string {
	return blinkRe.ReplaceAllString(statusLineRe.ReplaceAllString(screen, "…"), "")
}

// pace is the edit interval for the next tick. sinceLimit is zero right after
// Telegram asked for a wait, and the time since the last such request otherwise.
// ponytail: the limit is not documented, so this guesses at it; measure and
// set a fixed interval if Telegram publishes one.
func pace(interval time.Duration, sinceLimit time.Duration) time.Duration {
	switch {
	case sinceLimit == 0:
		return min(interval*3/2, watchSlowest)
	case sinceLimit > watchCalm && interval > watchEvery:
		return max(interval*2/3, watchEvery)
	}
	return interval
}

// call runs one Telegram request, waiting out the 429 it names. It returns how
// many of those waits it took. Other errors and a third 429 go to the caller.
func (s *Service) call(ctx context.Context, do func() error) (waits int, err error) {
	for tries := 0; ; tries++ {
		err := do()
		n, ok := retryAfter(err)
		if err == nil || !ok || tries == 2 {
			return tries, err
		}
		wait := time.Duration(n+1) * watchSecond
		log.Printf("/watch: Telegram asks to wait %s", wait)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return tries, ctx.Err()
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
	topic  int64 // the topic whose screen is on air, or zero
	owner  any   // the watch that set topic, so an older one cannot clear it
}

func (w *watcher) start(parent context.Context, topic int64, run func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(parent)
	w.mu.Lock()
	old := w.cancel
	w.owner, w.cancel, w.topic = new(int), cancel, topic
	w.mu.Unlock()
	if old != nil {
		old()
	}
	owner := w.owner
	go func() {
		defer cancel()
		run(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.owner == owner { // a newer watch has taken over otherwise
			w.topic = 0
		}
	}()
}

// onAir reports whether a watch is showing a screen in the topic.
func (w *watcher) onAir(topic int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return topic != 0 && w.topic == topic
}

func (w *watcher) stop() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.cancel != nil {
		w.cancel()
		w.owner, w.cancel, w.topic = nil, nil, 0
	}
}

// watch streams a pane into one Telegram message that is edited in place.
func (s *Service) watch(ctx context.Context, chatID, threadID int64, arg string) error {
	name := strings.TrimSpace(arg)
	if !tmuxSessionRe.MatchString(name) {
		return errors.New("usage: /watch <session>")
	}
	if _, err := s.Tmux(ctx, "has-session", "-t", "="+name); err != nil {
		return err
	}
	// Text typed where the screen is shown belongs to this session from now on.
	topic := max(s.cfg.StreamTopicID, threadID)
	if topic != 0 {
		s.bind(topic, name)
	}
	log.Printf("/watch session=%s", name)
	s.watcher.start(ctx, topic, func(ctx context.Context) { s.runWatch(ctx, chatID, name) })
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
	_, err = s.call(ctx, func() error {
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
		_, err := s.call(context.Background(), func() error {
			return s.tg.Edit(context.Background(), chatID, messageID, stopped+screen)
		})
		if err != nil {
			log.Printf("/watch final edit session=%s error: %v", name, err)
		}
	}()

	ticker := time.NewTicker(watchEvery)
	defer ticker.Stop()
	interval, shown, key := watchEvery, time.Now(), quiet(screen)
	var limited time.Time     // the last 429, zero until the first one
	var failedSince time.Time // start of the current run of failed ticks
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if slowed := pace(interval, time.Since(limited)); slowed != interval {
			interval = slowed
			ticker.Reset(interval)
			log.Printf("/watch session=%s: editing every %s", name, interval)
		}
		next, err := snapshot()
		if err == nil && next != screen {
			// Animation alone is refreshed on the heartbeat, so that a long
			// wait still shows a moving timer.
			now := time.Now()
			if nextKey := quiet(next); nextKey != key || now.Sub(shown) >= watchHeartbeat {
				var waits int
				waits, err = s.call(ctx, func() error { return s.tg.Edit(ctx, chatID, messageID, live+next) })
				if err == nil {
					if waits > 0 {
						limited = now
					}
					screen, shown, key = next, now, nextKey
				}
			}
		}
		if err == nil {
			failedSince = time.Time{}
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
