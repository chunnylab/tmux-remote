package tmuxremote

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// tmuxSessionRe rejects anything tmux could read as a target other than a session name.
var tmuxSessionRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func parseTail(arg string) (name string, lines int, err error) {
	name, n, _ := strings.Cut(strings.TrimSpace(arg), " ")
	if !tmuxSessionRe.MatchString(name) {
		return "", 0, errors.New("usage: /tail <session> [lines 1-300]")
	}
	if lines, err = parseLines(n); err != nil {
		return "", 0, err
	}
	return name, lines, nil
}

// parseLines reads the optional line count. Empty means the default of 80.
func parseLines(n string) (int, error) {
	if n == "" {
		return 80, nil
	}
	v, err := strconv.Atoi(n)
	if err != nil || v < 1 || v > 300 {
		return 0, errors.New("line count must be 1-300")
	}
	return v, nil
}

func parseSay(arg string) (name, msg string, err error) {
	name, msg, _ = strings.Cut(strings.TrimSpace(arg), " ")
	if !tmuxSessionRe.MatchString(name) || msg == "" {
		return "", "", errors.New("usage: /say <session> <message>")
	}
	// A raw newline submits early and splits one prompt into several.
	msg = strings.Join(strings.Fields(msg), " ")
	return name, msg, nil
}

func (s *Service) ls(ctx context.Context) string {
	out, err := s.Tmux(ctx, "list-panes", "-a", "-F", "#{session_name} | #{pane_current_command} | #{pane_current_path}")
	if err != nil {
		return err.Error()
	}
	return tidyPane(out, 3900)
}

func (s *Service) tail(ctx context.Context, arg string) string {
	name, lines, err := parseTail(arg)
	if err != nil {
		return err.Error()
	}
	// The leading has-session pins the name to an exact match, because a bare
	// -t name also matches a prefix (e.g. "a4" would hit "a440").
	if _, err := s.Tmux(ctx, "has-session", "-t", "="+name); err != nil {
		return err.Error()
	}
	out, err := s.Tmux(ctx, "capture-pane", "-p", "-q", "-t", name, "-S", "-"+strconv.Itoa(lines))
	if err != nil {
		return err.Error()
	}
	return tidyPane(out, 3900)
}

// say types one line into a session and presses Enter. Agent programs can be
// typed into freely; anything else, a plain shell above all, needs an unlock.
func (s *Service) say(ctx context.Context, arg string, quiet bool) string {
	name, msg, err := parseSay(arg)
	if err != nil {
		return err.Error()
	}
	// Each step stops on failure, so nothing is typed into an unverified pane.
	if _, err := s.Tmux(ctx, "has-session", "-t", "="+name); err != nil {
		return err.Error()
	}
	// The leading = pins the name to an exact match, because a bare -t name also
	// matches a prefix (e.g. "a4" would hit "a440").
	prog, err := s.Tmux(ctx, "display", "-p", "-t", name, "#{pane_current_command}")
	if err != nil {
		return err.Error()
	}
	prog = strings.TrimSpace(prog)
	via, ok := s.unlock.authorize(prog, s.agents, time.Now())
	log.Printf("/say session=%s program=%s via=%s allowed=%v text=%q", name, prog, via, ok, msg)
	if !ok {
		return fmt.Sprintf("not sent: session %s is running %s; send /unlock <6-digit code> first (unlock lasts %d minutes)", name, prog, s.cfg.UnlockMinutes)
	}
	for _, argv := range [][]string{
		// A pane in copy mode (mouse scroll) routes keys through its own key
		// table instead of the app, so leave the mode before typing.
		{"if", "-t", name, "-F", "#{pane_in_mode}", "send-keys -t " + name + " -X cancel"},
		{"send-keys", "-t", name, "-l", "--", msg},
		{"send-keys", "-t", name, "Enter"},
	} {
		if _, err := s.Tmux(ctx, argv...); err != nil {
			return err.Error()
		}
	}
	if quiet {
		return ""
	}
	return "sent; check output with /tail " + name
}

// tmuxOut runs one tmux command and returns its output, or tmux's own error text.
func TmuxOut(ctx context.Context, argv ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "tmux", argv...).Output()
	if err == nil {
		return string(out), nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && len(ee.Stderr) > 0 {
		return "", fmt.Errorf("tmux error: %s", strings.TrimSpace(string(ee.Stderr)))
	}
	return "", fmt.Errorf("tmux error: %w", err)
}

// tidyPane strips the right-hand padding and empty bottom lines tmux pads a capture
// with, then keeps the newest maxRunes runes so the reply fits one Telegram message.
func tidyPane(s string, maxRunes int) string {
	lines := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " \t")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	s = strings.Join(lines, "\n")
	if r := []rune(s); len(r) > maxRunes {
		s = "(showing end of screen)\n" + string(r[len(r)-(maxRunes-40):])
	}
	if s == "" {
		return "(empty screen)"
	}
	return s
}
