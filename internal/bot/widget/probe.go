// Package widget проверяет доступность sendWidget у бота
package widget

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/devWaylander/auto-time-report/internal/secret"
)

const widgetProbeHTML = `<style>
.days {
  display: grid;
  grid-template-columns: 4.4em 2.2em auto;
  gap: 3px 8px;
  padding: 6px 9px;
  border-left: 3px solid var(--tg-theme-link-color);
  border-radius: 5px;
  background: var(--tg-theme-secondary-bg-color);
  font-variant-numeric: tabular-nums;
}
</style>
<div class="days">
  <span>Пн 16.11</span><span>8ч</span><span>☑️ вручную</span>
  <span>Вт 17.11</span><span>8ч</span><span>🔹</span>
  <span>Ср 18.11</span><span>8ч</span><span>🔹</span>
  <span>Чт 19.11</span><span></span><span>▫️ сегодня</span>
  <span>Пт 20.11</span><span></span><span>▫️</span>
</div>`

// Probe проверяет новый метод Bot API на тестовых данных
func Probe(ctx context.Context, client *http.Client, baseURL string, token secret.String, ownerID int64) error {
	if baseURL == "" {
		baseURL = "https://api.telegram.org"
	}
	form := url.Values{
		"chat_id":              {strconv.FormatInt(ownerID, 10)},
		"html":                 {widgetProbeHTML},
		"width":                {"224"},
		"caption":              {"Тест HTML-виджета · 24ч из 40ч по норме (не хватает 16ч)"},
		"disable_notification": {"true"},
	}
	endpoint := strings.TrimRight(baseURL, "/") + "/bot" + token.Reveal() + "/sendWidget"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var result struct {
		OK          bool   `json:"ok"`
		ErrorCode   int    `json:"error_code"`
		Description string `json:"description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return fmt.Errorf("HTTP %d: %w", resp.StatusCode, err)
	}
	if !result.OK {
		return fmt.Errorf("%d %s", result.ErrorCode, result.Description)
	}
	return nil
}
