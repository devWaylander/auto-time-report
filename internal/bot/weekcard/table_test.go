package weekcard

import (
	"strings"
	"testing"
)

func TestTableAlignsEmptyDays(t *testing.T) {
	const nbsp = "&#160;"
	for _, tc := range []struct {
		total        string
		mondaySpaces int
		emptySpaces  int
	}{
		{"7ч", 2, 4},
		{"7ч 30м", 6, 8},
	} {
		rows := renderDayRow("Пн 19.10", "8ч", "🔹") + renderDayRow("Вт 20.10", tc.total, "🔹") + renderDayRow("Ср 21.10", "", "▫️")
		got := alignWeekRows(rows)
		for _, row := range []string{
			"<code>Пн&#160;19.10&#160;· 8ч" + strings.Repeat(nbsp, tc.mondaySpaces) + "</code>🔹",
			"<code>Ср&#160;21.10&#160;&#160; " + strings.Repeat(nbsp, tc.emptySpaces) + "</code>▫️",
		} {
			if !strings.Contains(got, row) {
				t.Errorf("duration %s: missing %q in %s", tc.total, row, got)
			}
		}
	}
}

func TestWeekTablePreservesUnsupportedArchiveRows(t *testing.T) {
	const rows = `<tr><td>Пн 19.10</td><td>8ч</td><td>☑️</td></tr><tr><td colspan="3"><b>Примечание</b></td></tr>`
	rich := RichMessage("<b>Неделя 19.10-23.10.2026</b>\n"+weekDaysOpen+rows+weekDaysClose+"\n<b>Итого: 8ч</b>", false)
	want := strings.Replace(rows, "☑️</td>", "☑️&#8288;</td>", 1)
	if rich == nil || !strings.Contains(rich.HTML, weekDaysOpen+want+weekDaysClose) {
		t.Fatalf("unsupported archive table was changed: %+v", rich)
	}
}

func TestArchivedWeekLayouts(t *testing.T) {
	const header = "<b>Неделя 12.10-16.10.2026</b>\n"
	const summary = "\n<b>Итого: 14ч</b>"
	const savedText = header + "<pre>Пн 12.10  8ч        ☑️ вручную\nВт 13.10  6ч из 8ч  ☑️\n    ABC-1 4ч, ABC-2 2ч\n</pre>" + summary
	const savedQuote = header + "<blockquote><code>Пн 12.10 8ч ☑️ вручную\nВт 13.10 6ч ☑️ норма 8ч\n    ABC-1 4ч, ABC-2 2ч</code></blockquote>" + summary
	const displayedText = `<p><b>Неделя 12.10-16.10.2026</b></p><blockquote><table compact>` +
		`<tr><td><code>Пн&#160;12.10&#160;· 8ч&#160;&#160;</code>☑️ вручную</td></tr>` +
		`<tr><td><code>Вт&#160;13.10&#160;· 6ч&#160;&#160;</code>☑️ норма 8ч</td></tr>` +
		`<tr><td>↳ ABC-1 4ч, ABC-2 2ч</td></tr></table></blockquote><p>&#8288;<br><b>Итого: 14ч</b></p>`
	const savedTable = header + `<blockquote><table compact><tr><td>Пн 12.10</td><td>8ч</td><td>☑️</td></tr>` +
		`<tr><td>Вт 13.10</td><td>7ч 30м</td><td>☑️ норма 8ч</td></tr><tr><td colspan="3">↳ ABC-1 7ч, ABC-2 30м</td></tr>` +
		"</table></blockquote>\n<b>Итого: 15ч 30м</b>"
	wantTable := `<p><b>Неделя 12.10-16.10.2026</b></p><blockquote><table compact>` +
		`<tr><td><code>Пн&#160;12.10&#160;· 8ч` + strings.Repeat("&#160;", 6) + `</code>☑️</td></tr>` +
		`<tr><td><code>Вт&#160;13.10&#160;· 7ч&#160;30м&#160;&#160;</code>☑️ норма 8ч</td></tr>` +
		`<tr><td>↳ ABC-1 7ч, ABC-2 30м</td></tr></table></blockquote><p>&#8288;<br><b>Итого: 15ч 30м</b></p>`
	for _, tc := range []struct{ input, want string }{
		{savedText, displayedText}, {savedQuote, displayedText}, {savedTable, wantTable},
	} {
		got := RichMessage(FormatArchive(tc.input), false)
		if got == nil || got.HTML != tc.want {
			t.Errorf("archived layout for %s: %+v", tc.input, got)
		}
	}
}
