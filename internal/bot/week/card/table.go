package card

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
)

const (
	weekDaysOpen    = "<blockquote><table compact>"
	weekDaysClose   = "</table></blockquote>"
	weekStatusEmoji = `[▫☑⚠✏✅🔸🔹]\x{FE0F}?`
	wordJoinerHTML  = "&#8288;"
)

var emojiOnlyWeekCell = regexp.MustCompile(`<td>(` + weekStatusEmoji + `)</td>`)
var savedWeekRow = regexp.MustCompile(`<tr><td>([^<&]+)</td><td>([^<&]*)</td><td>([^<]+)</td></tr>|<tr><td colspan="3">(↳ [^<]*)</td></tr>`)

func renderDayRow(date, total, status string) string {
	return "<tr><td>" + date + "</td><td>" + total + "</td><td>" + status + "</td></tr>"
}

func renderAlignedDayRow(date, total, status string, durationWidth int) string {
	const nbsp = "&#160;"
	prefix := strings.ReplaceAll(date, " ", nbsp)
	if total != "" {
		prefix += nbsp + "· " + strings.ReplaceAll(total, " ", nbsp)
	} else if durationWidth > 0 {
		prefix += nbsp + nbsp + " "
	}
	// Обычный пробел перед временем позволяет перенести его на узком экране
	prefix += strings.Repeat(nbsp, durationWidth-utf8.RuneCountInString(total)+2)
	return "<tr><td><code>" + prefix + "</code>" + status + "</td></tr>"
}

func renderDayIssues(issues string) string {
	return `<tr><td colspan="3">↳ ` + issues + "</td></tr>"
}

// alignWeekRows выравнивает значки по самой длинной длительности, в том числе в сохранённых итогах
func alignWeekRows(rows string) string {
	matched := savedWeekRow.FindAllStringSubmatch(rows, -1)
	var durationWidth, matchedBytes int
	for _, row := range matched {
		matchedBytes += len(row[0])
		durationWidth = max(durationWidth, utf8.RuneCountInString(row[2]))
	}
	if matchedBytes != len(rows) {
		// Не перестраиваем таблицу частично, если архив содержит другую разметку
		// U+2060 удерживает обычную высоту старых ячеек со значком на Android
		return emojiOnlyWeekCell.ReplaceAllString(rows, `<td>${1}`+wordJoinerHTML+`</td>`)
	}
	var aligned strings.Builder
	for _, row := range matched {
		if row[4] != "" {
			aligned.WriteString("<tr><td>")
			aligned.WriteString(row[4])
			aligned.WriteString("</td></tr>")
		} else {
			aligned.WriteString(renderAlignedDayRow(row[1], row[2], row[3], durationWidth))
		}
	}
	return aligned.String()
}

func splitWeekTable(text string) (header, rows, footer string, ok bool) {
	header, rest, ok := strings.Cut(text, weekDaysOpen)
	if !ok {
		return "", "", "", false
	}
	rows, footer, ok = strings.Cut(rest, weekDaysClose)
	if !ok {
		return "", "", "", false
	}
	return strings.TrimSpace(header), rows, strings.TrimSpace(footer), true
}

// HasTable проверяет, можно ли открыть карточку с таблицей в Mini App
func HasTable(text string) bool {
	_, _, _, ok := splitWeekTable(text)
	return ok
}

// RichMessage собирает сообщение для Telegram и возвращает nil для обычного текста
func RichMessage(text string, collapsed bool) *models.InputRichMessage {
	header, rows, footer, ok := splitWeekTable(text)
	if !ok {
		return nil
	}
	table := weekDaysOpen + alignWeekRows(rows) + weekDaysClose
	paragraph := func(text string) string {
		// Между абзацами Telegram может не оставлять отступ. U+2060 сохраняет пустую строку
		text = strings.ReplaceAll(text, "\n\n", "\n"+wordJoinerHTML+"\n")
		return "<p>" + strings.ReplaceAll(text, "\n", "<br>") + "</p>"
	}
	if footer != "" {
		// Невидимый символ сохраняет одну пустую строку перед итогами
		footer = wordJoinerHTML + "\n" + footer
	}
	if collapsed {
		table = "<details><summary>Отобразить старый формат</summary>" + table + "</details>"
	}
	return &models.InputRichMessage{
		HTML: paragraph(header) + table + paragraph(footer),
	}
}
