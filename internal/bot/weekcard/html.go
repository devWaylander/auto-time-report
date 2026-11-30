package weekcard

import (
	_ "embed"
	"html/template"
	"io"
)

//go:embed week_card.html
var weekCardHTML string

var weekCard = template.Must(template.New("week card").Parse(weekCardHTML))

// WriteHTML отдаёт самодостаточный HTML для Mini App и будущего виджета
func WriteHTML(w io.Writer, text string) error {
	header, rows, footer, ok := splitWeekTable(text)
	if !ok {
		header = text
	}
	// Разметка приходит из рендерера бота или сохранённого им итога
	return weekCard.Execute(w, struct{ Header, Rows, Footer template.HTML }{
		Header: template.HTML(header), Rows: template.HTML(rows), Footer: template.HTML(footer),
	})
}
