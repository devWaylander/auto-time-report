package settings

import (
	"testing"
	"time"
)

func TestParseVacation(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2026, m, d, 0, 0, 0, 0, time.UTC) }
	tests := []struct {
		in         string
		today      time.Time
		start, end string
		wantErr    bool
	}{
		{in: "27.10-31.10", today: day(10, 20), start: "2026-10-27", end: "2026-10-31"},
		{in: "28.12 - 05.01", today: day(12, 1), start: "2026-12-28", end: "2027-01-05"},
		{in: "05.01-10.01", today: day(12, 20), start: "2027-01-05", end: "2027-01-10"},
		{in: "19.10-21.10", today: day(10, 20), start: "2026-10-19", end: "2026-10-21"},
		{in: "31.02-05.03", today: day(1, 10), wantErr: true},
		{in: "01.01-01.06", today: day(1, 10), wantErr: true},
		{in: "завтра", today: day(1, 10), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			start, end, err := parseVacation(tt.in, tt.today)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %v-%v", start, end)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if start.Format("2006-01-02") != tt.start || end.Format("2006-01-02") != tt.end {
				t.Fatalf("got %s-%s, want %s-%s", start.Format("2006-01-02"), end.Format("2006-01-02"), tt.start, tt.end)
			}
		})
	}
}
