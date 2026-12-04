// Package notify sends alerts to a person: the status page is passive, so
// problems like "the stocks file is missing" also go to Telegram.
package notify

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Notifier delivers a short text message.
type Notifier interface {
	Notify(ctx context.Context, text string) error
}

// Multi sends to all notifiers, logging (not returning) individual failures.
type Multi struct {
	List []Notifier
	Log  *slog.Logger
}

func (m Multi) Notify(ctx context.Context, text string) error {
	for _, n := range m.List {
		if err := n.Notify(ctx, text); err != nil && m.Log != nil {
			m.Log.Error("уведомление не отправлено", "error", err)
		}
	}
	return nil
}

// Log writes notifications to the application log.
type Log struct{ L *slog.Logger }

func (l Log) Notify(_ context.Context, text string) error {
	l.L.Warn("УВЕДОМЛЕНИЕ", "text", text)
	return nil
}

// Telegram sends messages via a bot.
type Telegram struct {
	Token  string
	ChatID string
	API    string // default https://api.telegram.org
	HTTP   *http.Client
}

func (t Telegram) Notify(ctx context.Context, text string) error {
	api := t.API
	if api == "" {
		api = "https://api.telegram.org"
	}
	hc := t.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	form := url.Values{"chat_id": {t.ChatID}, "text": {text}, "disable_web_page_preview": {"true"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/bot"+t.Token+"/sendMessage", strings.NewReader(form.Encode()))
	if err != nil {
		return t.clean(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return t.clean(err) // the URL contains the bot token
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		return fmt.Errorf("telegram: HTTP %d: %s", resp.StatusCode, t.mask(string(b)))
	}
	return nil
}

func (t Telegram) clean(err error) error { return fmt.Errorf("telegram: %s", t.mask(err.Error())) }

func (t Telegram) mask(s string) string {
	if t.Token == "" {
		return s
	}
	return strings.ReplaceAll(s, t.Token, "***")
}
