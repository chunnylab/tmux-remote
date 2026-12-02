# tmux-remote

A Go library for reading and typing into local tmux sessions over Telegram, so you can monitor and steer Claude Code work from your phone without opening SSH or tmux.

It is a library, not a standalone daemon. Only one process may poll a Telegram bot token, so your bot host (for example `hermes-agent`) receives updates from Telegram and forwards tmux commands here. There is no AI in the path; each command runs fixed tmux steps.

## Commands

| Command | Action |
|---|---|
| `/ls` | List active sessions, running programs, and working directories |
| `/tail <session> [lines 1-300]` | Capture the screen of a session (default 80 lines) |
| `/watch <session>` | Stream a session screen continuously by editing one message |
| `/stop` | Stop watching |
| `/say <session> <message>` | Type a single-line message into a session and press Enter |
| `/unlock <6-digit code>` | Allow `/say` to type into terminal panes for the configured duration |
| `/lock` | Lock terminal input immediately |

`/say` sends a single line; newlines in the input are collapsed into spaces.

`/watch` posts one message and edits it every 2 seconds when the screen changes. Claude Code animations (the status spinner, elapsed time, and blinking cursor in front of the active tool) do not trigger immediate edits and instead refresh every 30 seconds. Telegram has no bot streaming API, so the view trails reality by roughly 2 seconds, renders as plain uncolored text, and watches one session at a time. Watching continues until `/stop`, another `/watch`, or 5 consecutive minutes of tmux or Telegram errors, and updates the header to "Stopped watching" on exit.

Telegram enforces an undocumented, variable rate limit on message edits. Measurements on 2026-12-01 editing every 2 seconds hit HTTP 429 after 291 s, 291 s, and 501 s in three runs (requiring 21 s to 101 s backoffs) and ran without a 429 in two runs of 9 and 22 minutes; payload size made no difference. When a 429 occurs, `/watch` pauses for the requested `retry_after` window, multiplies its edit interval by 1.5x (up to 10 seconds), and eases back toward 2 seconds after 30 minutes without a 429.

The topic showing the live screen binds to that session until `/watch` is called for another session. Inside that topic, plain messages (not starting with `/`) and `/say` without a session name route straight to the bound session. Bindings reset when the host restarts.

While watching is active in a topic, the bot deletes incoming commands handled by this package in that topic and skips confirmation replies because the result is already visible on the screen. This keeps the live screen as the bottom message in the topic. Error replies remain visible. After `/stop` or when watching ends, messages are no longer deleted and normal confirmations resume.

When the host sets `StreamTopicID`, `/watch` posts into that topic instead of the main chat so commands typed elsewhere do not push the live screen out of view. Using topics in a direct chat with a bot requires enabling threaded mode via `setMySettings` and creating a topic via `createForumTopic`.

## Security

- **`/say` types on your local keyboard:** Anyone controlling an allowed Telegram account on the host can type into Claude Code.
- **Exact session matching:** `/say a4 ...` will not match session `a440`, and `/say` exits pane copy mode before sending keys so scroll mode does not swallow input.
- **Plain terminals are locked by default:** `/say` types into programs listed in `AgentPrograms` without unlocking. Any other pane requires `/unlock` with a 6-digit TOTP code from an authenticator app (30-second window, locks for 10 minutes after 5 wrong codes).
- **Host audit logging:** Every `/say` attempt logs the session, running program, authorization source, and message text to the host journal.
- **Chat filtering belongs to the host:** This package trusts messages passed to `Handle`; enforce allowed Telegram chat IDs in your host process.

## Using as a library

```go
import tmuxremote "github.com/chunnylab/tmux-remote"

service, err := tmuxremote.New(tmuxremote.Config{
    AgentPrograms: []string{"claude", "agy"},
    UnlockMinutes: 10,
    TOTPSecret:    os.Getenv("TOTP_SECRET"),
    StreamTopicID: 20978,
}, host) // host implements Telegram (Send, Edit, Delete)
```

Pass every incoming chat message to `service.Handle(ctx, tmuxremote.Message{...})` with chat ID, topic ID (0 for the main chat), message ID (0 if deletion is not supported), and text. If `handled` is false, the host handles the message itself. Command help lines are available from `service.Help()`.

Install:

```bash
go get github.com/chunnylab/tmux-remote@latest
```

## Tests

```bash
go test -race ./...
```

The test suite mocks tmux and Telegram; no local tmux session, Telegram bot, or authenticator app is required.
