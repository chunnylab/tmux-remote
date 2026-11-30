// tmux-remote reads and types into local tmux sessions from Telegram, so a phone
// can follow up work running in Claude Code.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const envPath = "~/.config/tmux-remote/.env"

type Config struct {
	TelegramToken  string
	AllowedChatIDs map[int64]bool
	AgentPrograms  map[string]bool
	UnlockMinutes  int
	TOTPSecret     []byte
}

type App struct {
	cfg     *Config
	client  *http.Client
	unlock  *unlockState
	watcher *watcher

	// tmux runs one tmux command and returns its output. send and edit talk to
	// one Telegram chat; send returns the message ID. Tests replace all three.
	tmux func(ctx context.Context, argv ...string) (string, error)
	send func(ctx context.Context, chatID int64, text string) (int64, error)
	edit func(ctx context.Context, chatID, messageID int64, text string) error
}

func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func loadConfig() (*Config, error) {
	home, _ := os.UserHomeDir()
	loadEnvFile(filepath.Join(home, ".config", "tmux-remote", ".env"))

	cfg := &Config{
		TelegramToken:  strings.TrimSpace(os.Getenv("TELEGRAM_BOT_TOKEN")),
		AgentPrograms:  parseList(os.Getenv("SAY_AGENT_PROGRAMS"), "claude"),
		UnlockMinutes:  10,
		TOTPSecret:     nil,
		AllowedChatIDs: make(map[int64]bool),
	}
	for _, part := range strings.Split(os.Getenv("TELEGRAM_ALLOWED_CHAT_IDS"), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("TELEGRAM_ALLOWED_CHAT_IDS มีค่า %q ที่ไม่ใช่ตัวเลข", part)
		}
		cfg.AllowedChatIDs[id] = true
	}
	if v := strings.TrimSpace(os.Getenv("UNLOCK_MINUTES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 120 {
			return nil, errors.New("UNLOCK_MINUTES ต้องเป็น 1-120")
		}
		cfg.UnlockMinutes = n
	}
	if v := strings.TrimSpace(os.Getenv("TOTP_SECRET")); v != "" {
		secret, err := parseTOTPSecret(v)
		if err != nil {
			return nil, err
		}
		cfg.TOTPSecret = secret
	}
	return cfg, nil
}

// parseList reads a comma-separated setting. Empty means the single default.
func parseList(v, fallback string) map[string]bool {
	if strings.TrimSpace(v) == "" {
		v = fallback
	}
	out := make(map[string]bool)
	for _, item := range strings.Split(v, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out[item] = true
		}
	}
	return out
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.TelegramToken == "" {
		log.Fatal("TELEGRAM_BOT_TOKEN is required (set it in " + envPath + ")")
	}

	app := &App{
		cfg:     cfg,
		client:  &http.Client{Timeout: 45 * time.Second},
		unlock:  &unlockState{secret: cfg.TOTPSecret},
		watcher: &watcher{},
		tmux:    tmuxOut,
	}
	app.send, app.edit = app.telegramSend, app.telegramEdit
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	log.Printf("tmux-remote started (agent_programs=%v, unlock_minutes=%d, totp=%v, allowed_chats=%d)",
		programs(cfg.AgentPrograms), cfg.UnlockMinutes, len(cfg.TOTPSecret) > 0, len(cfg.AllowedChatIDs))
	app.runTelegramLoop(ctx)
	log.Println("tmux-remote stopped cleanly")
}

func programs(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for p := range m {
		out = append(out, p)
	}
	// Sorted so the log line and /help read the same on every start.
	sort.Strings(out)
	return out
}

// --- Telegram ---

func (a *App) tgAPI(ctx context.Context, method string, payload any) ([]byte, error) {
	endpoint := fmt.Sprintf("https://api.telegram.org/bot%s/%s", a.cfg.TelegramToken, method)
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		// The request URL carries the bot token, so drop it before the error
		// reaches the journal.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return data, fmt.Errorf("telegram %s HTTP %d: %s", method, resp.StatusCode, string(data))
	}
	return data, nil
}

func (a *App) telegramSend(ctx context.Context, chatID int64, text string) (int64, error) {
	data, err := a.tgAPI(ctx, "sendMessage", map[string]any{"chat_id": chatID, "text": text})
	if err != nil {
		return 0, err
	}
	var resp struct {
		Result struct {
			MessageID int64 `json:"message_id"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return 0, err
	}
	return resp.Result.MessageID, nil
}

func (a *App) telegramEdit(ctx context.Context, chatID, messageID int64, text string) error {
	_, err := a.tgAPI(ctx, "editMessageText", map[string]any{
		"chat_id":    chatID,
		"message_id": messageID,
		"text":       text,
	})
	return err
}

func (a *App) runTelegramLoop(ctx context.Context) {
	var offset int64
	for {
		if ctx.Err() != nil {
			return
		}
		data, err := a.tgAPI(ctx, "getUpdates", map[string]any{
			"offset":          offset,
			"timeout":         30,
			"allowed_updates": []string{"message"},
		})
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("getUpdates error: %v (retrying in 5s)", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(5 * time.Second):
			}
			continue
		}
		var resp tgUpdateResponse
		if err := json.Unmarshal(data, &resp); err != nil || !resp.OK {
			continue
		}
		for _, upd := range resp.Result {
			if upd.UpdateID >= offset {
				offset = upd.UpdateID + 1
			}
			if upd.Message != nil && strings.TrimSpace(upd.Message.Text) != "" {
				a.onTelegramMessage(ctx, upd.Message)
			}
		}
	}
}

func (a *App) onTelegramMessage(ctx context.Context, msg *tgMessage) {
	chatID := msg.Chat.ID
	text := strings.TrimSpace(msg.Text)

	if len(a.cfg.AllowedChatIDs) == 0 {
		if text == "/whoami" {
			a.reply(ctx, chatID, fmt.Sprintf("Chat ID ของคุณคือ: %d\nนำค่านี้ไปใส่ใน TELEGRAM_ALLOWED_CHAT_IDS ใน %s แล้วรีสตาร์ท tmux-remote", chatID, envPath))
		}
		return
	}
	if !a.cfg.AllowedChatIDs[chatID] {
		log.Printf("Blocked unauthorized chat_id=%d", chatID)
		return
	}

	log.Printf("command chat_id=%d %s", chatID, commandName(text))
	if reply := a.handleCommand(ctx, chatID, text); reply != "" {
		a.reply(ctx, chatID, reply)
	}
}

// reply sends one message and logs a failure instead of returning it.
func (a *App) reply(ctx context.Context, chatID int64, text string) {
	if _, err := a.send(ctx, chatID, text); err != nil {
		log.Printf("sendMessage error: %v", err)
	}
}

// commandName keeps the journal free of message text: /say logs its own line.
func commandName(text string) string {
	return strings.SplitN(text, " ", 2)[0]
}

func (a *App) handleCommand(ctx context.Context, chatID int64, text string) string {
	cmd, arg, _ := strings.Cut(text, " ")
	switch cmd {
	case "/help", "/start":
		return a.help()
	case "/ls":
		return a.ls(ctx)
	case "/tail":
		return a.tail(ctx, arg)
	case "/say":
		return a.say(ctx, arg)
	case "/watch":
		if err := a.watch(ctx, chatID, arg); err != nil {
			return err.Error()
		}
		return ""
	case "/stop":
		a.watcher.stop()
		return "หยุดดูแล้ว"
	case "/unlock":
		return a.unlock.tryUnlock(arg, time.Now(), a.cfg.UnlockMinutes)
	case "/lock":
		a.unlock.lock()
		return "ล็อกแล้ว การพิมพ์ลง terminal ต้องใช้ /unlock อีกครั้ง"
	}
	return "ไม่รู้จักคำสั่ง พิมพ์ /help เพื่อดูคำสั่งทั้งหมด"
}

func (a *App) help() string {
	return "คำสั่งของ tmux-remote:\n" +
		"/ls - แสดง tmux session ทั้งหมด\n" +
		"/tail <session> [จำนวนบรรทัด 1-300] - อ่านจอของ session นั้น (ค่าเริ่มต้น 80)\n" +
		"/watch <session> - ดูจอของ session นั้นแบบอัปเดตต่อเนื่อง\n" +
		"/stop - หยุดดู\n" +
		"/say <session> <ข้อความ> - พิมพ์ข้อความลงใน session นั้นแล้ว Enter\n" +
		fmt.Sprintf("  พิมพ์ลง %s ได้เลย ส่วน terminal หรือโปรแกรมอื่นต้องปลดล็อกก่อน\n", strings.Join(programs(a.cfg.AgentPrograms), ", ")) +
		fmt.Sprintf("/unlock <รหัส 6 หลักจาก authenticator> - อนุญาตให้พิมพ์ลง terminal ได้ %d นาที\n", a.cfg.UnlockMinutes) +
		"/lock - ล็อกกลับทันที"
}

type tgMessage struct {
	Chat tgChat `json:"chat"`
	Text string `json:"text"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgUpdateResponse struct {
	OK     bool       `json:"ok"`
	Result []tgUpdate `json:"result"`
}
