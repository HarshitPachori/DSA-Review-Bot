package handler

import (
	"bytes"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	_ "github.com/lib/pq"
)

var (
	db   *sql.DB
	once sync.Once
)

func getDB() *sql.DB {
	once.Do(func() {
		conn, err := sql.Open("postgres", os.Getenv("DATABASE_URL"))
		if err != nil {
			panic(err)
		}
		conn.SetMaxOpenConns(2)
		conn.SetMaxIdleConns(1)
		db = conn
	})
	return db
}

func Handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/health":
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	case "/api/send-due-reviews":
		if r.Method != http.MethodPost || !validSecret(r.Header.Get("X-Cron-Secret"), os.Getenv("CRON_SECRET")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handleSendDue(w)
	case "/api/telegram-webhook":
		if r.Method != http.MethodPost || !validSecret(r.Header.Get("X-Telegram-Bot-Api-Secret-Token"), os.Getenv("TG_WEBHOOK_SECRET")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		handleWebhook(w, r)
	default:
		http.NotFound(w, r)
	}
}

func validSecret(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

type tgUpdate struct {
	Message *struct {
		Chat struct {
			ID       int64  `json:"id"`
			Username string `json:"username"`
		} `json:"chat"`
		Text string `json:"text"`
	} `json:"message"`
	CallbackQuery *struct {
		ID      string `json:"id"`
		Data    string `json:"data"`
		Message struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

func handleWebhook(w http.ResponseWriter, r *http.Request) {
	var upd tgUpdate
	if err := json.NewDecoder(r.Body).Decode(&upd); err != nil {
		w.WriteHeader(http.StatusOK)
		return
	}

	if upd.CallbackQuery != nil {
		handleCallback(upd.CallbackQuery.ID, upd.CallbackQuery.Message.Chat.ID, upd.CallbackQuery.Message.MessageID, upd.CallbackQuery.Data)
		w.WriteHeader(http.StatusOK)
		return
	}

	if upd.Message != nil {
		chatID := upd.Message.Chat.ID
		text := strings.TrimSpace(upd.Message.Text)
		_, _ = getDB().Exec(
			`INSERT INTO users (chat_id, username) VALUES ($1, $2) ON CONFLICT (chat_id) DO NOTHING`,
			chatID, upd.Message.Chat.Username,
		)

		switch {
		case strings.HasPrefix(text, "/start"):
			sendTG(chatID, "DSA Spaced Repetition Bot ready.\n\n/add <title> | <pattern> | <invariant>\n/due — list due problems\n/stats — view retention & pattern analytics", nil)
		case strings.HasPrefix(text, "/add "):
			handleAdd(chatID, strings.TrimPrefix(text, "/add "))
		case text == "/due":
			handleDue(chatID)
		case text == "/stats":
			handleStats(chatID)
		}
	}
	w.WriteHeader(http.StatusOK)
}

func handleAdd(chatID int64, raw string) {
	parts := strings.Split(raw, "|")
	if len(parts) < 3 {
		sendTG(chatID, "Usage: /add <title> | <pattern> | <invariant>", nil)
		return
	}
	title, pattern, inv := strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
	var id int
	err := getDB().QueryRow(
		`INSERT INTO problems (chat_id, title, pattern, invariant) VALUES ($1, $2, $3, $4) RETURNING id`,
		chatID, title, pattern, inv,
	).Scan(&id)
	if err != nil {
		sendTG(chatID, "Failed to save problem.", nil)
		return
	}
	sendTG(chatID, fmt.Sprintf("Saved #%d [%s] — %s\nFirst review in 3 days.", id, pattern, title), nil)
}

func handleDue(chatID int64) {
	rows, err := getDB().Query(
		`SELECT id, title, pattern, stage FROM problems
		 WHERE chat_id = $1 AND next_review_at <= CURRENT_DATE AND stage != 'done'
		 ORDER BY next_review_at ASC LIMIT 10`, chatID,
	)
	if err != nil {
		sendTG(chatID, "Error fetching due problems.", nil)
		return
	}
	defer rows.Close()

	var lines []string
	for rows.Next() {
		var id int
		var title, pattern, stage string
		if err := rows.Scan(&id, &title, &pattern, &stage); err == nil {
			lines = append(lines, fmt.Sprintf("#%d (%s) %s — %s", id, stage, title, pattern))
		}
	}
	if len(lines) == 0 {
		sendTG(chatID, "Zero problems due today.", nil)
		return
	}
	sendTG(chatID, "Due now:\n"+strings.Join(lines, "\n"), nil)
}

func handleStats(chatID int64) {
	var total, mastered, due, misses int
	_ = getDB().QueryRow(`
		SELECT
			COUNT(*),
			COUNT(*) FILTER (WHERE stage = 'done'),
			COUNT(*) FILTER (WHERE stage != 'done' AND next_review_at <= CURRENT_DATE),
			COALESCE(SUM(miss_count), 0)
		FROM problems WHERE chat_id = $1`, chatID,
	).Scan(&total, &mastered, &due, &misses)

	if total == 0 {
		sendTG(chatID, "No problems logged yet. Use /add <title> | <pattern> | <invariant>", nil)
		return
	}

	pct := (mastered * 100) / total
	msg := fmt.Sprintf("Your DSA Stats\nTotal: %d | Mastered: %d (%d%%) | Due Today: %d | Misses: %d\n\nBy Pattern:", total, mastered, pct, due, misses)

	rows, err := getDB().Query(`
		SELECT pattern, COUNT(*), COUNT(*) FILTER (WHERE stage = 'done')
		FROM problems WHERE chat_id = $1
		GROUP BY pattern ORDER BY COUNT(*) DESC LIMIT 10`, chatID)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var pat string
			var cnt, done int
			if err := rows.Scan(&pat, &cnt, &done); err == nil {
				msg += fmt.Sprintf("\n• %s: %d/%d mastered", pat, done, cnt)
			}
		}
	}
	sendTG(chatID, msg, nil)
}

func handleSendDue(w http.ResponseWriter) {
	rows, err := getDB().Query(`
		WITH ranked AS (
			SELECT id, chat_id, title, pattern, invariant, stage,
			       ROW_NUMBER() OVER (PARTITION BY chat_id ORDER BY next_review_at ASC) AS rn
			FROM problems
			WHERE next_review_at <= CURRENT_DATE
			  AND stage != 'done'
			  AND (last_pinged_at IS NULL OR last_pinged_at < CURRENT_DATE)
		)
		SELECT id, chat_id, title, pattern, invariant, stage
		FROM ranked WHERE rn <= 4`)
	if err != nil {
		http.Error(w, "db error", http.StatusInternalServerError)
		return
	}
	defer rows.Close()

	sent := 0
	for rows.Next() {
		var id int
		var chatID int64
		var title, pattern, inv, stage string
		if err := rows.Scan(&id, &chatID, &title, &pattern, &inv, &stage); err != nil {
			continue
		}
		text := fmt.Sprintf("[%s] %s\nPattern: %s\nInvariant: %s", strings.ToUpper(stage), title, pattern, inv)
		kb := map[string]any{
			"inline_keyboard": [][]map[string]string{{
				{"text": "Got It", "callback_data": fmt.Sprintf("ok:%d", id)},
				{"text": "Forgot", "callback_data": fmt.Sprintf("miss:%d", id)},
				{"text": "Snooze 1d", "callback_data": fmt.Sprintf("snooze:%d", id)},
			}},
		}
		if sendTG(chatID, text, kb) {
			_, _ = getDB().Exec(`UPDATE problems SET last_pinged_at = CURRENT_DATE WHERE id = $1 AND chat_id = $2`, id, chatID)
			sent++
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"sent": sent})
}

func handleCallback(cbID string, chatID, msgID int64, data string) {
	parts := strings.Split(data, ":")
	if len(parts) != 2 {
		return
	}
	action := parts[0]
	id, err := strconv.Atoi(parts[1])
	if err != nil {
		return
	}

	var status string
	switch action {
	case "ok":
		res, _ := getDB().Exec(`
			UPDATE problems
			SET stage = CASE WHEN stage = 'day3' THEN 'day7' ELSE 'done' END,
			    next_review_at = CASE WHEN stage = 'day3' THEN CURRENT_DATE + 4 ELSE next_review_at END
			WHERE id = $1 AND chat_id = $2 AND stage != 'done'`, id, chatID)
		if n, _ := res.RowsAffected(); n > 0 {
			status = "Updated — nice recall."
		} else {
			status = "Already updated."
		}
	case "miss":
		_, _ = getDB().Exec(`
			UPDATE problems
			SET next_review_at = CURRENT_DATE + 1, miss_count = miss_count + 1
			WHERE id = $1 AND chat_id = $2`, id, chatID)
		status = "Marked forgotten — retrying tomorrow."
	case "snooze":
		_, _ = getDB().Exec(`
			UPDATE problems
			SET next_review_at = CURRENT_DATE + 1
			WHERE id = $1 AND chat_id = $2`, id, chatID)
		status = "Snoozed 1 day."
	default:
		return
	}

	postTG("answerCallbackQuery", map[string]any{"callback_query_id": cbID, "text": status})
	postTG("editMessageText", map[string]any{"chat_id": chatID, "message_id": msgID, "text": status})
}

func sendTG(chatID int64, text string, replyMarkup any) bool {
	payload := map[string]any{"chat_id": chatID, "text": text}
	if replyMarkup != nil {
		payload["reply_markup"] = replyMarkup
	}
	return postTG("sendMessage", payload)
}

func postTG(method string, payload any) bool {
	body, _ := json.Marshal(payload)
	url := fmt.Sprintf("https://api.telegram.org/bot%s/%s", os.Getenv("TELEGRAM_BOT_TOKEN"), method)
	resp, err := http.Post(url, "application/json", bytes.NewReader(body))
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
