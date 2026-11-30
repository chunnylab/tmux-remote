package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseTailAndSay(t *testing.T) {
	if name, lines, err := parseTail("a440"); err != nil || name != "a440" || lines != 80 {
		t.Fatalf("default tail: %q %d %v", name, lines, err)
	}
	if name, lines, err := parseTail("a440 12"); err != nil || name != "a440" || lines != 12 {
		t.Fatalf("tail 12: %q %d %v", name, lines, err)
	}
	for _, bad := range []string{"", "a440 0", "a440 301", "a440 abc", "a440.x", "../x", "a440 12 extra"} {
		if _, _, err := parseTail(bad); err == nil {
			t.Fatalf("/tail %q: want error", bad)
		}
	}

	if name, msg, err := parseSay("a440 ทำต่อ\nแล้ว รัน test"); err != nil || name != "a440" || msg != "ทำต่อ แล้ว รัน test" {
		t.Fatalf("/say: %q %q %v", name, msg, err)
	}
	if _, msg, err := parseSay("a440 -x hi"); err != nil || msg != "-x hi" {
		t.Fatalf("leading dash is message text: %q %v", msg, err)
	}
	for _, bad := range []string{"", "a440", "a440 ", "a440.x hi", "a440.x", "../x hi"} {
		if _, _, err := parseSay(bad); err == nil {
			t.Fatalf("/say %q: want error", bad)
		}
	}
}

func TestTidyPane(t *testing.T) {
	if got := tidyPane("  a  \t\n  b   \n\n\n", 3900); got != "  a\n  b" {
		t.Fatalf("got %q", got)
	}
	if got := tidyPane("   \n\n", 3900); got != "(จอว่าง)" {
		t.Fatalf("blank pane: got %q", got)
	}
	if got := tidyPane(strings.Repeat("x", 100)+"END", 60); got != "(แสดงเฉพาะท้ายจอ)\n"+strings.Repeat("x", 17)+"END" {
		t.Fatalf("tail cut: got %q", got)
	}
}

// fakeTmux records every tmux command and answers as if the pane runs prog.
func fakeTmux(prog string) (func(context.Context, ...string) (string, error), *[][]string) {
	calls := &[][]string{}
	return func(_ context.Context, argv ...string) (string, error) {
		*calls = append(*calls, argv)
		if argv[0] == "display" {
			return prog + "\n", nil
		}
		return "", nil
	}, calls
}

func typed(calls [][]string) [][]string {
	var out [][]string
	for _, c := range calls {
		if c[0] == "send-keys" || c[0] == "if" {
			out = append(out, c)
		}
	}
	return out
}

func TestSayGuardAndSequence(t *testing.T) {
	agents := map[string]bool{"claude": true}
	locked := &unlockState{}
	unlocked := &unlockState{until: time.Now().Add(5 * time.Minute)}

	cases := []struct {
		name, prog string
		unlock     *unlockState
		wantRefuse string
	}{
		{"shell locked", "bash", locked, "ไม่ส่ง"},
		{"other program locked", "btop", locked, "ไม่ส่ง"},
		{"shell unlocked", "bash", unlocked, ""},
		{"agent needs no unlock", "claude", locked, ""},
	}
	for _, tc := range cases {
		run, calls := fakeTmux(tc.prog)
		a := &App{cfg: &Config{AgentPrograms: agents, UnlockMinutes: 10}, tmux: run, unlock: tc.unlock}
		reply := a.say(context.Background(), "main echo hi")
		if tc.wantRefuse == "" && !strings.HasPrefix(reply, "ส่งแล้ว") {
			t.Fatalf("%s: want sent, got %q", tc.name, reply)
		}
		if tc.wantRefuse != "" {
			if !strings.HasPrefix(reply, tc.wantRefuse) || len(typed(*calls)) != 0 {
				t.Fatalf("%s: want refusal with nothing typed, got %q calls=%v", tc.name, reply, typed(*calls))
			}
			continue
		}
		want := [][]string{
			{"if", "-t", "main", "-F", "#{pane_in_mode}", "send-keys -t main -X cancel"},
			{"send-keys", "-t", "main", "-l", "--", "echo hi"},
			{"send-keys", "-t", "main", "Enter"},
		}
		if got := typed(*calls); strings.Join(flatten(got), ";") != strings.Join(flatten(want), ";") {
			t.Fatalf("%s: sequence\n got %v\nwant %v", tc.name, got, want)
		}
		if (*calls)[0][0] != "has-session" || (*calls)[0][2] != "=main" {
			t.Fatalf("%s: exact session check must come first, got %v", tc.name, (*calls)[0])
		}
	}
}

func flatten(calls [][]string) []string {
	var out []string
	for _, c := range calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func TestSayStopsWhenSessionIsMissing(t *testing.T) {
	calls := &[][]string{}
	run := func(_ context.Context, argv ...string) (string, error) {
		*calls = append(*calls, argv)
		return "", errors.New("tmux error: can't find session: nope")
	}
	a := &App{cfg: &Config{AgentPrograms: map[string]bool{"claude": true}}, tmux: run, unlock: &unlockState{}}
	reply := a.say(context.Background(), "nope hi")
	if !strings.Contains(reply, "can't find session") || len(*calls) != 1 {
		t.Fatalf("got %q calls=%v", reply, *calls)
	}
}
