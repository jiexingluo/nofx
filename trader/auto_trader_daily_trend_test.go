package trader

import (
	"math"
	"testing"
	"time"

	"nofx/market"
	"nofx/store"
)

func flatBars(closes ...float64) []market.Kline {
	bars := make([]market.Kline, len(closes))
	for i, c := range closes {
		bars[i] = market.Kline{High: c + 1, Low: c - 1, Close: c, CloseTime: int64(i+1) * 1000}
	}
	return bars
}

func TestDailyBreakout(t *testing.T) {
	rising := make([]float64, 60)
	for i := range rising {
		rising[i] = 100 + float64(i)
	}
	ok, strength := dailyBreakout(rising, 20, 50)
	if !ok || math.Abs(strength-(159.0/158.0-1)) > 1e-12 {
		t.Fatalf("rising series: got ok=%v strength=%v", ok, strength)
	}

	equal := append(append([]float64{}, rising[:59]...), 158) // ties the prior high
	if ok, _ := dailyBreakout(equal, 20, 50); ok {
		t.Fatal("a close equal to the prior high must not count as a breakout")
	}

	// Pops above its 20-day high but is still far below the 50-day EMA.
	belowTrend := make([]float64, 0, 61)
	for i := 0; i < 40; i++ {
		belowTrend = append(belowTrend, 200)
	}
	for i := 0; i < 20; i++ {
		belowTrend = append(belowTrend, 100)
	}
	belowTrend = append(belowTrend, 110)
	if ok, _ := dailyBreakout(belowTrend, 20, 50); ok {
		t.Fatal("a breakout below the trend EMA must not count")
	}

	if ok, _ := dailyBreakout(rising[:20], 20, 50); ok {
		t.Fatal("too little history must not signal")
	}
}

func TestWilderATRConstantRange(t *testing.T) {
	// Every bar spans close±1 around a flat close: true range is 2 throughout.
	if got := wilderATR(flatBars(100, 100, 100, 100, 100, 100), 3); math.Abs(got-2) > 1e-12 {
		t.Fatalf("ATR = %v, want 2", got)
	}
	if got := wilderATR(flatBars(100, 100), 3); got != 0 {
		t.Fatalf("too few bars should give 0, got %v", got)
	}
}

func TestChandelierStopUsesOnlyClosesAfterEntry(t *testing.T) {
	bars := []market.Kline{
		{Close: 150, CloseTime: 500}, // before entry: ignored
		{Close: 110, CloseTime: 1500},
		{Close: 105, CloseTime: 2500},
	}
	if got := chandelierStop(bars, 1000, 100, 2, 3); got != 104 {
		t.Fatalf("stop = %v, want best close 110 − 3×2 = 104", got)
	}
	if got := chandelierStop(bars[:1], 1000, 100, 2, 3); got != 94 {
		t.Fatalf("no close since entry: stop = %v, want entry 100 − 6 = 94", got)
	}
}

func TestClosedDailyBarsDropsTheFormingBar(t *testing.T) {
	now := time.UnixMilli(2_500)
	got := closedDailyBars(flatBars(1, 2, 3), now) // close times 1000, 2000, 3000
	if len(got) != 2 || got[1].Close != 2 {
		t.Fatalf("expected the bar closing after now to be dropped, got %+v", got)
	}
}

func TestDailyTrendNotional(t *testing.T) {
	// 1.5% of 164 = 2.46 at risk; a 3×4 = 12 stop on a 100 price is 12% away.
	if got := dailyTrendNotional(164, 0.015, 100, 4, 3); math.Abs(got-20.5) > 1e-9 {
		t.Fatalf("notional = %v, want 20.5", got)
	}
	if got := dailyTrendNotional(164, 0.015, 100, 0, 3); got != 0 {
		t.Fatalf("zero ATR must size to 0, got %v", got)
	}
}

func TestDailyTrendConfigSwitchAndDefaults(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	at := &AutoTrader{config: AutoTraderConfig{StrategyConfig: &cfg}}
	if _, on := at.dailyTrendConfig(); on {
		t.Fatal("no daily_trend block: mode must be off")
	}
	cfg.RiskControl.DailyTrend = &store.DailyTrendConfig{Enabled: false}
	if _, on := at.dailyTrendConfig(); on {
		t.Fatal("enabled=false: mode must be off")
	}
	cfg.RiskControl.DailyTrend = &store.DailyTrendConfig{Enabled: true, RiskPerTrade: 0.015}
	got, on := at.dailyTrendConfig()
	if !on {
		t.Fatal("enabled=true: mode must be on")
	}
	if got.RiskPerTrade != 0.015 || got.BreakoutDays != 20 || got.TrendEMADays != 50 || got.ATRDays != 14 ||
		got.ATRMultiple != 3 || got.MaxHoldDays != 60 || got.MaxPositions != 3 || got.EntryWindowHours != 4 ||
		len(got.Symbols) != len(store.DefaultDailyTrendSymbols) {
		t.Fatalf("defaults not applied / explicit value lost: %+v", got)
	}
}

// Regression for 2026-11-07…11-11: risk-sized notional of ~9.5 USDT sat under
// the trader's 10 USDT order floor and every signal was rejected, so the mode
// never traded. It must now top up to the floor, not skip.
func TestDailyTrendSizedNotionalTopsUpToTheOrderFloor(t *testing.T) {
	// The live failure: 1.5% of 164 = 2.46 risk against a very wide daily stop
	// (3 × 115 / 1330 ≈ 26%) sizes to ~9.5 USDT — under the floor, so it must
	// be topped up to 10.5 rather than skipped.
	if n := dailyTrendNotional(164, 0.015, 1330, 115, 3); n < 9 || n > 10 {
		t.Fatalf("test premise broken: risk-sized notional %.2f is not ~9.5", n)
	}
	notional, ok := dailyTrendSizedNotional(164, 0.015, 1330, 115, 3, 10)
	if !ok || notional != 10.5 {
		t.Fatalf("got (%v, %v), want the 10.5 USDT floor", notional, ok)
	}
	// A coin whose stop is so wide that the floor would risk >3% of equity is
	// still skipped: 60% stop ⇒ 10.5×0.6/164 = 3.8%.
	if _, ok := dailyTrendSizedNotional(164, 0.015, 100, 20, 3, 10); ok {
		t.Fatal("a top-up that doubles the risk must be refused")
	}
	// Sizes above the floor are left alone.
	if n, ok := dailyTrendSizedNotional(10000, 0.015, 100, 2, 3, 10); !ok || n != 2500 {
		t.Fatalf("got (%v, %v), want the risk-sized 2500", n, ok)
	}
	if _, ok := dailyTrendSizedNotional(164, 0.015, 100, 0, 3, 10); ok {
		t.Fatal("zero ATR must not size a trade")
	}
}

func TestDailyTrendFloorDefaultsToTheTraderMinimum(t *testing.T) {
	// trader/binance rejects anything under 10 USDT on every symbol; the
	// daily-trend floor must never be lower than that.
	if dailyTrendDefaultMinNotional < 10 {
		t.Fatalf("default floor %.1f is under the trader's 10 USDT check", dailyTrendDefaultMinNotional)
	}
	for _, sym := range []string{"ZECUSDT", "1000PEPEUSDT", "XMRUSDT"} {
		floor := dailyTrendMinNotional[sym]
		if floor == 0 {
			floor = dailyTrendDefaultMinNotional
		}
		if floor < 10 {
			t.Fatalf("%s floor %.1f would be rejected", sym, floor)
		}
	}
}

// Regression for 2026-11-23: candidate 19.152017 vs exchange-rounded 19.152000
// cancelled and re-placed the identical stop 24 times in a row.
func TestShouldRaiseDailyStopIgnoresTickRoundingChurn(t *testing.T) {
	if shouldRaiseDailyStop(19.152000, 19.152017, true) {
		t.Fatal("sub-0.1% tick-rounding delta must not trigger cancel/replace churn")
	}
	if !shouldRaiseDailyStop(19.152000, 21.233843, true) {
		t.Fatal("material chandelier raise must replace the resting stop")
	}
	if !shouldRaiseDailyStop(0, 17.413864, false) {
		t.Fatal("missing resting stop must always be placed")
	}
	if shouldRaiseDailyStop(19.152000, 0, true) {
		t.Fatal("non-positive candidate must never replace a stop")
	}
}

func TestDailyBreakoutScoreNormalizesByATR(t *testing.T) {
	// Coin A breaks out +3% with 3% daily ATR (1.0 ATR move);
	// Coin B breaks out +4% with 12% daily ATR (0.33 ATR noise).
	// Volatility-adjusted ranking must prefer A over B.
	scoreA := dailyBreakoutScore(0.03, 100, 3)
	scoreB := dailyBreakoutScore(0.04, 100, 12)
	if scoreA <= scoreB {
		t.Fatalf("expected clean breakout scoreA (%.3f) > noisy scoreB (%.3f)", scoreA, scoreB)
	}
}

func TestEffectiveDailyTrendLimitsBearRegime(t *testing.T) {
	bullBTC := flatBars(makeSeq(60, 100, 1)...)  // close 159 > EMA50
	bearBTC := flatBars(makeSeq(60, 200, -1)...) // close 141 < EMA50

	cfg := store.DailyTrendConfig{MaxPositions: 5, RiskPerTrade: 0.02, TrendEMADays: 50, BearRegime: "half"}
	if mp, r, paused, _ := effectiveDailyTrendLimits(cfg, bullBTC); mp != 5 || r != 0.02 || paused {
		t.Fatalf("bull BTC should not throttle: got (%d, %v, %v)", mp, r, paused)
	}
	if mp, r, paused, note := effectiveDailyTrendLimits(cfg, bearBTC); mp != 2 || math.Abs(r-0.01) > 1e-12 || paused || note == "" {
		t.Fatalf("bear BTC with half should throttle to (2, 0.01, false): got (%d, %v, %v, %q)", mp, r, paused, note)
	}

	cfgPause := cfg
	cfgPause.BearRegime = "pause"
	if mp, _, paused, _ := effectiveDailyTrendLimits(cfgPause, bearBTC); !paused || mp != 0 {
		t.Fatalf("bear BTC with pause should block new entries: got (%d, paused=%v)", mp, paused)
	}

	cfgOff := cfg
	cfgOff.BearRegime = "off"
	if mp, r, paused, _ := effectiveDailyTrendLimits(cfgOff, bearBTC); mp != 5 || r != 0.02 || paused {
		t.Fatalf("bear_regime=off must never throttle: got (%d, %v, %v)", mp, r, paused)
	}
}

func TestSymbolDailyTrendMinNotionalCombinesFloors(t *testing.T) {
	dyn := map[string]float64{"ALTUSDT": 5, "BIGUSDT": 25, "BTCUSDT": 5}
	if got := symbolDailyTrendMinNotional("ALTUSDT", dyn); got != 10 {
		t.Fatalf("ALTUSDT floor = %v, want 10 (trader minimum)", got)
	}
	if got := symbolDailyTrendMinNotional("BIGUSDT", dyn); got != 25 {
		t.Fatalf("BIGUSDT floor = %v, want 25 (dynamic exchange filter)", got)
	}
	if got := symbolDailyTrendMinNotional("BTCUSDT", dyn); got != 50 {
		t.Fatalf("BTCUSDT floor = %v, want 50 (static override)", got)
	}
}

func makeSeq(n int, start, step float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = start + float64(i)*step
	}
	return out
}

func TestExtremeGreedBrake(t *testing.T) {
	if isExtremeGreedBlocked(0, 95) {
		t.Fatal("disabled brake (0) must never block")
	}
	if isExtremeGreedBlocked(75, 74) {
		t.Fatal("F&G 74 must not trigger 75 brake")
	}
	if !isExtremeGreedBlocked(75, 75) || !isExtremeGreedBlocked(75, 88) {
		t.Fatal("F&G >= 75 must trigger extreme-greed brake")
	}
}

// Regression for 2026-11-30: restarting at :53 drifted the hourly loop to
// 00:53 UTC instead of 00:01 UTC.
func TestNextAlignedCycleDelayLandsAtHourlyOffset(t *testing.T) {
	offset := 65 * time.Second
	cases := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{"mid-hour restart aligns to next :01:05", time.Date(2026, 11, 30, 15, 38, 0, 0, time.UTC), time.Date(2026, 11, 30, 16, 1, 5, 0, time.UTC)},
		{"just after 00:00 hits 00:01:05", time.Date(2026, 12, 1, 0, 0, 10, 0, time.UTC), time.Date(2026, 12, 1, 0, 1, 5, 0, time.UTC)},
		{"too close to :01:05 skips double-fire", time.Date(2026, 12, 1, 0, 0, 50, 0, time.UTC), time.Date(2026, 12, 1, 1, 1, 5, 0, time.UTC)},
		{"23:01:06 lands at 00:01:05 UTC", time.Date(2026, 11, 30, 23, 1, 6, 0, time.UTC), time.Date(2026, 12, 1, 0, 1, 5, 0, time.UTC)},
	}
	for _, tc := range cases {
		d := nextAlignedCycleDelay(tc.now, time.Hour, offset)
		got := tc.now.Add(d)
		if !got.Equal(tc.want) {
			t.Errorf("%s: got %v (delay %v), want %v", tc.name, got, d, tc.want)
		}
	}
}

// Regression for 2026-11-30 FIGHTUSDT: daily close 0.01093, ATR 0.001133;
// entering at 00:01 near 0.0112 is fine, chasing +28.2% at 0.014016 is blocked.
func TestIntradayChaseGuardBlocksVerticalSpike(t *testing.T) {
	if isIntradayChaseTooFar(0.01120, 0.01093, 0.001133) {
		t.Fatal("small +0.24xATR move near 00:01 open must be allowed")
	}
	if !isIntradayChaseTooFar(0.014016, 0.01093, 0.001133) {
		t.Fatal("chasing +2.72xATR (+28.2%) above daily close must be blocked")
	}
	if isIntradayChaseTooFar(0.01050, 0.01093, 0.001133) {
		t.Fatal("pullback below daily close must never be treated as a chase")
	}
}

// Regression for 2026-12-01: under bear_regime=half (2% -> 1% risk) on a $159
// account, approve signals like EULUSDT (2.05% risk at 10.50 floor) must be
// allowed up to 3.0%, while high-vol caution signals (EVAA 2.79%) stay capped
// at 2.0%.
func TestDailyTrendFloorRiskCapBearRegimeSmallAccount(t *testing.T) {
	approveCap := dailyTrendFloorRiskCap(0.02, 0.01, 1.0)
	if math.Abs(approveCap-0.03) > 1e-12 {
		t.Fatalf("bear approve cap = %v, want 0.03", approveCap)
	}
	cautionCap := dailyTrendFloorRiskCap(0.02, 0.005, 0.5)
	if math.Abs(cautionCap-0.02) > 1e-12 {
		t.Fatalf("bear caution cap = %v, want 0.02", cautionCap)
	}
	bullCap := dailyTrendFloorRiskCap(0.02, 0.02, 1.0)
	if math.Abs(bullCap-0.04) > 1e-12 {
		t.Fatalf("bull approve cap = %v, want 0.04", bullCap)
	}

	// EULUSDT-like approve: 31% stop -> 10.50 floor risks 2.04% on $159.15 -> allowed
	if n, ok := dailyTrendSizedNotionalWithCap(159.15, 0.01, approveCap, 100, 10.33, 3, 10); !ok || n != 10.5 {
		t.Fatalf("approve 2.04%% floor risk should open at 10.5, got (%v, %v)", n, ok)
	}
	// EVAA-like caution: 42% stop -> 10.50 floor risks 2.77% > 2.0% caution cap -> skipped
	if _, ok := dailyTrendSizedNotionalWithCap(159.15, 0.005, cautionCap, 100, 14.0, 3, 10); ok {
		t.Fatal("caution 2.77% floor risk must still be skipped under 2.0% cap")
	}
}
