package binance

import (
	"testing"
	"time"
)

// Regression for 2026-11-30: lastSyncTime (2026-11-22) was 8.6 days old, so a
// single /fapi/v1/userTrades call without endTime only returned [Nov 22, Nov 29]
// and silently missed FIGHTUSDT's Nov 30 open/close forever.
func TestSplitBinanceTradeWindowsCoversMultiWeekGap(t *testing.T) {
	start := time.Date(2026, 11, 22, 0, 0, 51, 0, time.UTC)
	end := time.Date(2026, 11, 30, 14, 54, 27, 0, time.UTC)

	windows := splitBinanceTradeWindows(start, end)
	if len(windows) != 2 {
		t.Fatalf("expected 2 windows for 8.6d gap, got %d: %+v", len(windows), windows)
	}
	for i, w := range windows {
		if d := w[1].Sub(w[0]); d > 7*24*time.Hour || d <= 0 {
			t.Fatalf("window %d duration %v violates Binance 7-day cap", i, d)
		}
	}
	if !windows[0][0].Equal(start) || !windows[len(windows)-1][1].Equal(end) {
		t.Fatalf("windows do not cover [start, end]: first=%v last=%v", windows[0][0], windows[len(windows)-1][1])
	}

	// Normal <7d query must stay a single API call.
	short := splitBinanceTradeWindows(end.Add(-3*24*time.Hour), end)
	if len(short) != 1 {
		t.Fatalf("3-day gap should use 1 window, got %d", len(short))
	}

	// Very old startTime must be bounded to binanceMaxTradeWindows.
	ancient := splitBinanceTradeWindows(end.Add(-200*24*time.Hour), end)
	if len(ancient) != binanceMaxTradeWindows {
		t.Fatalf("200-day gap should cap at %d windows, got %d", binanceMaxTradeWindows, len(ancient))
	}
}
