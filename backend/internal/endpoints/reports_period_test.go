package endpoints

import (
	"testing"
	"time"
)

func TestResolvePeriodCalendarYear(t *testing.T) {
	now := time.Date(2026, time.November, 1, 10, 0, 0, 0, time.UTC)

	tests := []struct {
		key   string
		label string
		start time.Time
		end   time.Time
	}{
		{"ytd", "Current YTD", time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC), now},
		{"fy-1", "FY 2025", time.Date(2025, time.January, 1, 0, 0, 0, 0, time.UTC), time.Date(2025, time.December, 31, 23, 59, 59, 0, time.UTC)},
		{"fy-2", "FY 2024", time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC), time.Date(2024, time.December, 31, 23, 59, 59, 0, time.UTC)},
	}
	for _, tc := range tests {
		spec, err := resolvePeriod(tc.key, now)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", tc.key, err)
		}
		if spec.Label != tc.label || !spec.Start.Equal(tc.start) || !spec.End.Equal(tc.end) {
			t.Fatalf("%s: got %q %v - %v", tc.key, spec.Label, spec.Start, spec.End)
		}
	}
}

func TestBuildMonthlyBalancesStartsInJanuary(t *testing.T) {
	spec, err := resolvePeriod("fy-1", time.Date(2026, time.March, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	months := buildMonthlyBalances(spec, map[string][]MonthlyLedger{})
	if len(months) != 12 || months[0].Month != "Jan" || months[11].Month != "Dec" {
		t.Fatalf("expected Jan..Dec, got %+v", months)
	}
}
