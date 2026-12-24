package trader

import (
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"nofx/trader/types"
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
	if got.RiskPerTrade != 0.015 || got.BreakoutDays != 20 || got.ShortBreakoutDays != 15 ||
		got.TrendEMADays != 50 || got.ATRDays != 14 || got.ATRMultiple != 3 ||
		got.MaxHoldDays != 60 || got.MaxPositions != 3 || got.EntryWindowHours != 4 ||
		got.BreakevenR != 1.0 || len(got.Symbols) != len(store.DefaultDailyTrendSymbols) {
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

type fakeDailyTrendTrader struct {
	types.Trader
	balance           map[string]interface{}
	positions         []map[string]interface{}
	prices            map[string]float64
	stepPrec          map[string]int
	openOrders        map[string][]types.OpenOrder
	setStopErr        error
	openLongCalls     []fakeOrderCall
	openShortCalls    []fakeOrderCall
	closeLongCalls    []fakeOrderCall
	closeShortCalls   []fakeOrderCall
	setStopCalls      []fakeStopCall
	cancelStopSymbols []string
}

type fakeOrderCall struct {
	symbol   string
	quantity float64
	leverage int
}

type fakeStopCall struct {
	symbol       string
	positionSide string
	quantity     float64
	stopPrice    float64
}

func (f *fakeDailyTrendTrader) GetBalance() (map[string]interface{}, error) {
	if f.balance != nil {
		return f.balance, nil
	}
	return map[string]interface{}{}, nil
}

func (f *fakeDailyTrendTrader) GetPositions() ([]map[string]interface{}, error) {
	return f.positions, nil
}

func (f *fakeDailyTrendTrader) GetMarketPrice(symbol string) (float64, error) {
	if p, ok := f.prices[symbol]; ok {
		return p, nil
	}
	return 0, errors.New("price not found")
}

func (f *fakeDailyTrendTrader) SetMarginMode(symbol string, isCrossMargin bool) error { return nil }

func (f *fakeDailyTrendTrader) OpenLong(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	f.openLongCalls = append(f.openLongCalls, fakeOrderCall{symbol: symbol, quantity: quantity, leverage: leverage})
	return map[string]interface{}{"orderId": int64(101)}, nil
}

func (f *fakeDailyTrendTrader) OpenShort(symbol string, quantity float64, leverage int) (map[string]interface{}, error) {
	f.openShortCalls = append(f.openShortCalls, fakeOrderCall{symbol: symbol, quantity: quantity, leverage: leverage})
	return map[string]interface{}{"orderId": int64(202)}, nil
}

func (f *fakeDailyTrendTrader) CloseLong(symbol string, quantity float64) (map[string]interface{}, error) {
	f.closeLongCalls = append(f.closeLongCalls, fakeOrderCall{symbol: symbol, quantity: quantity})
	return map[string]interface{}{"orderId": int64(303)}, nil
}

func (f *fakeDailyTrendTrader) CloseShort(symbol string, quantity float64) (map[string]interface{}, error) {
	f.closeShortCalls = append(f.closeShortCalls, fakeOrderCall{symbol: symbol, quantity: quantity})
	return map[string]interface{}{"orderId": int64(404)}, nil
}

func (f *fakeDailyTrendTrader) SetStopLoss(symbol string, positionSide string, quantity, stopPrice float64) error {
	f.setStopCalls = append(f.setStopCalls, fakeStopCall{symbol: symbol, positionSide: positionSide, quantity: quantity, stopPrice: stopPrice})
	return f.setStopErr
}

func (f *fakeDailyTrendTrader) CancelStopLossOrders(symbol string) error {
	f.cancelStopSymbols = append(f.cancelStopSymbols, symbol)
	return nil
}

func (f *fakeDailyTrendTrader) GetOpenOrders(symbol string) ([]types.OpenOrder, error) {
	return f.openOrders[symbol], nil
}

func (f *fakeDailyTrendTrader) FormatQuantity(symbol string, quantity float64) (string, error) {
	if f.stepPrec != nil {
		if prec, ok := f.stepPrec[symbol]; ok {
			return fmt.Sprintf(fmt.Sprintf("%%.%df", prec), quantity), nil
		}
	}
	return fmt.Sprintf("%.6f", quantity), nil
}

func TestDailyTrendKlineLimitWarmsUpEMA200(t *testing.T) {
	if dailyTrendKlineLimit < 400 || dailyTrendKlineLimit >= 500 {
		t.Fatalf("dailyTrendKlineLimit = %d, want [400, 499] for EMA200 warmup in Binance weight=2 tier", dailyTrendKlineLimit)
	}
	if got := emaLast(nil, 200); got != 0 {
		t.Fatalf("empty emaLast = %v, want 0", got)
	}
	// Step series: seed at 1000, then 497 bars at 100. Seed bias must be < 1%.
	series := make([]float64, 498)
	series[0] = 1000
	for i := 1; i < len(series); i++ {
		series[i] = 100
	}
	ema := emaLast(series, 200)
	// True steady state is 100; remaining weight on 900-point seed delta is (199/201)^497 ≈ 0.00694 -> ~6.25.
	if math.Abs(ema-100) > 7.0 {
		t.Fatalf("EMA200 startup bias too large after 498 bars: got %.3f", ema)
	}
}

func TestClassifyDailyTrendRegimeThreeRegimes(t *testing.T) {
	// Fewer than 200 bars -> unknown, fail-safe pause in short_majors mode.
	shortHist := flatBars(makeSeq(199, 100, 1)...)
	if reg, _, _, _, ok := classifyDailyTrendRegime(shortHist, 50); ok || reg != regimeUnknown {
		t.Fatalf("199 bars must be regimeUnknown, got (%v, ok=%v)", reg, ok)
	}
	cfg := store.DailyTrendConfig{MaxPositions: 5, RiskPerTrade: 0.02, TrendEMADays: 50, BearRegime: "short_majors"}
	if mp, _, paused, _ := effectiveDailyTrendLimits(cfg, shortHist); !paused || mp != 0 {
		t.Fatalf("short_majors with <200 BTC bars must pause safely, got (mp=%d, paused=%v)", mp, paused)
	}

	// Regime 1: Bull (rising 400 bars -> close > EMA50 > EMA200).
	bullBars := flatBars(makeSeq(400, 100, 1)...)
	if reg, _, _, _, ok := classifyDailyTrendRegime(bullBars, 50); !ok || reg != regimeBull {
		t.Fatalf("rising 400 bars: got (%v, ok=%v), want regimeBull", reg, ok)
	}
	if mp, r, paused, _ := effectiveDailyTrendLimits(cfg, bullBars); mp != 5 || r != 0.02 || paused {
		t.Fatalf("bull regime should allow longs unthrottled: got (%d, %v, %v)", mp, r, paused)
	}

	// Regime 2: Shallow Pullback (long uptrend 395 bars, then 5-bar dip below EMA50 while EMA50 > EMA200).
	shallow := make([]float64, 0, 400)
	for i := 0; i < 395; i++ {
		shallow = append(shallow, 100+float64(i))
	}
	for i := 0; i < 5; i++ {
		shallow = append(shallow, 420) // below EMA50 (~468) while EMA50 >> EMA200 (~395)
	}
	shallowBars := flatBars(shallow...)
	if reg, last, e50, e200, ok := classifyDailyTrendRegime(shallowBars, 50); !ok || reg != regimeShallowPullback {
		t.Fatalf("shallow pullback: got (%v, last=%.1f e50=%.1f e200=%.1f ok=%v), want regimeShallowPullback", reg, last, e50, e200, ok)
	}
	if mp, _, paused, _ := effectiveDailyTrendLimits(cfg, shallowBars); !paused || mp != 0 {
		t.Fatalf("shallow pullback must pause new entries: got (%d, paused=%v)", mp, paused)
	}

	// Regime 3: Structural Death Cross (declining 400 bars -> close < EMA50 < EMA200).
	deathBars := flatBars(makeSeq(400, 500, -1)...)
	if reg, last, e50, e200, ok := classifyDailyTrendRegime(deathBars, 50); !ok || reg != regimeDeathCross {
		t.Fatalf("death cross: got (%v, last=%.1f e50=%.1f e200=%.1f ok=%v), want regimeDeathCross", reg, last, e50, e200, ok)
	}
	if mp, _, paused, note := effectiveDailyTrendLimits(cfg, deathBars); !paused || mp != 0 || !strings.Contains(note, "death-cross") {
		t.Fatalf("death cross must disable longs: got (%d, paused=%v, note=%q)", mp, paused, note)
	}

	// Bull-flip helper detects BTC reclaiming EMA50 even if EMA50 < EMA200.
	reclaim := append(makeSeq(399, 500, -1), 250) // EMA50 is ~126, close jumps to 250 > EMA50
	if flip, _, _ := isBTCBullFlip(flatBars(reclaim...), 50); !flip {
		t.Fatal("BTC closing above EMA50 must trigger bull_flip")
	}
	if flip, _, _ := isBTCBullFlip(deathBars, 50); flip {
		t.Fatal("BTC closing below EMA50 must not trigger bull_flip")
	}
}

func TestDailyShortSignalsModesAndRanking(t *testing.T) {
	// Breakdown: 60 falling bars -> last close < prior 20-day low and < EMA50.
	falling := flatBars(makeSeq(60, 200, -1)...)
	ok, strength, kind, _ := dailyShortSignal(falling, "breakdown", 20, 50)
	if !ok || kind != "breakdown" || math.Abs(strength-(1-141.0/142.0)) > 1e-12 {
		t.Fatalf("breakdown: got ok=%v kind=%q strength=%v", ok, kind, strength)
	}
	// Tie with prior 20d low must NOT signal.
	tied := append([]market.Kline{}, falling[:59]...)
	tied = append(tied, market.Kline{Open: 143, High: 144, Low: 141, Close: 142, CloseTime: 60000})
	if ok, _, _, _ := dailyShortSignal(tied, "breakdown", 20, 50); ok {
		t.Fatal("close equal to prior 20d low must not trigger short breakdown")
	}

	// Pullback: downtrend (EMA20 < EMA50, close < EMA50), high > EMA10, red candle (close < open).
	pb := make([]market.Kline, 60)
	for i := 0; i < 59; i++ {
		c := 200 - float64(i)
		pb[i] = market.Kline{Open: c + 0.5, High: c + 1, Low: c - 1, Close: c, CloseTime: int64(i+1) * 1000}
	}
	// At i=59, prior closes end at 142, EMA10 ~ 146.5, EMA20 ~ 151.5, EMA50 ~ 166.
	pb[59] = market.Kline{Open: 148, High: 152, Low: 143, Close: 144, CloseTime: 60000}
	if ok, _, kind, _ := dailyShortSignal(pb, "pullback", 20, 50); !ok || kind != "pullback" {
		t.Fatalf("valid pullback must signal, got ok=%v kind=%q", ok, kind)
	}
	// Green candle (close > open) must NOT trigger pullback.
	pbGreen := append([]market.Kline{}, pb...)
	pbGreen[59] = market.Kline{Open: 143, High: 152, Low: 142, Close: 144, CloseTime: 60000}
	if ok, _, _, _ := dailyShortSignal(pbGreen, "pullback", 20, 50); ok {
		t.Fatal("green candle must not trigger pullback short")
	}
	// Hybrid triggers on either pullback or breakdown.
	if ok, _, kind, _ := dailyShortSignal(pb, "hybrid", 20, 50); !ok || kind != "pullback" {
		t.Fatalf("hybrid on pullback bar: got ok=%v kind=%q", ok, kind)
	}
	if ok, _, kind, _ := dailyShortSignal(falling, "hybrid", 20, 50); !ok || kind != "breakdown" {
		t.Fatalf("hybrid on breakdown bar: got ok=%v kind=%q", ok, kind)
	}

	// Ranking + funding filter + held skip in findDailyShortSignals.
	dayClose := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	now := dayClose.Add(5 * time.Minute)
	makeBreakdownBars := func(dropPct float64) []market.Kline {
		out := make([]market.Kline, 60)
		for i := 0; i < 59; i++ {
			c := 100.0 - 0.5*float64(i) // ends at 71.0
			out[i] = market.Kline{Open: c, High: c + 2, Low: c - 2, Close: c, CloseTime: dayClose.Add(-time.Duration(59-i) * 24 * time.Hour).UnixMilli()}
		}
		last := 71.0 * (1 - dropPct)
		out[59] = market.Kline{Open: 71, High: 72, Low: last - 1, Close: last, CloseTime: dayClose.UnixMilli()}
		return out
	}
	barMap := map[string][]market.Kline{
		"ETHUSDT":  makeBreakdownBars(0.03), // 3% below 20d low
		"SOLUSDT":  makeBreakdownBars(0.08), // 8% below 20d low -> must rank #1 by raw depth
		"AVAXUSDT": makeBreakdownBars(0.10), // deeply negative funding -> filtered out
		"ADAUSDT":  makeBreakdownBars(0.09), // held -> skipped
	}
	fundMap := map[string][]market.FundingPoint{
		"ETHUSDT":  {{Time: dayClose.Add(-16 * time.Hour).UnixMilli(), Rate: 0.0001}, {Time: dayClose.Add(-8 * time.Hour).UnixMilli(), Rate: 0.0001}, {Time: dayClose.UnixMilli(), Rate: 0.0001}},
		"SOLUSDT":  {{Time: dayClose.Add(-16 * time.Hour).UnixMilli(), Rate: -0.00005}, {Time: dayClose.Add(-8 * time.Hour).UnixMilli(), Rate: -0.00005}, {Time: dayClose.UnixMilli(), Rate: -0.00005}}, // -0.00015/d >= -0.0002 -> OK
		"AVAXUSDT": {{Time: dayClose.Add(-16 * time.Hour).UnixMilli(), Rate: -0.0001}, {Time: dayClose.Add(-8 * time.Hour).UnixMilli(), Rate: -0.0001}, {Time: dayClose.UnixMilli(), Rate: -0.0001}},     // -0.0003/d < -0.0002 -> BLOCKED
	}
	at := &AutoTrader{}
	cfg := (store.DailyTrendConfig{
		Enabled:      true,
		BearRegime:   "short_majors",
		ShortSymbols: []string{"ETHUSDT", "SOLUSDT", "AVAXUSDT", "ADAUSDT", "solusdt"},
	}).WithDefaults()
	cands := at.findDailyShortSignals(cfg, dayClose, now, map[string]bool{"ADAUSDT": true},
		func(sym string) ([]market.Kline, error) { return barMap[sym], nil },
		func(sym string, limit int) ([]market.FundingPoint, error) { return fundMap[sym], nil },
		func(string, ...interface{}) {})
	if len(cands) != 2 {
		t.Fatalf("got %d short candidates (%+v), want 2 (SOLUSDT, ETHUSDT)", len(cands), cands)
	}
	if cands[0].symbol != "SOLUSDT" || cands[1].symbol != "ETHUSDT" {
		t.Fatalf("expected raw depth ranking [SOLUSDT, ETHUSDT], got [%s, %s]", cands[0].symbol, cands[1].symbol)
	}
	if cands[0].side != "short" || cands[1].side != "short" {
		t.Fatalf("short candidates must carry side=short: %+v", cands)
	}
}

func TestTrailingDailyFundingRateAndFilter(t *testing.T) {
	t0 := time.Date(2026, 12, 19, 0, 0, 0, 0, time.UTC)
	now := t0.Add(2 * time.Minute)
	// Include a print 24h earlier with +5ms jitter — must NOT be double-counted!
	pts8h := []market.FundingPoint{
		{Time: t0.Add(-24*time.Hour).UnixMilli() + 5, Rate: -0.0010},
		{Time: t0.Add(-16 * time.Hour).UnixMilli(), Rate: -0.0001},
		{Time: t0.Add(-8 * time.Hour).UnixMilli(), Rate: -0.00005},
		{Time: t0.UnixMilli(), Rate: -0.00005},
	}
	sum, ok := trailingDailyFundingRate(pts8h, now)
	if !ok || math.Abs(sum-(-0.0002)) > 1e-12 {
		t.Fatalf("8h 24h funding sum = (%v, %v), want (-0.0002, true)", sum, ok)
	}
	if isShortFundingBlocked(sum, -0.0002) {
		t.Fatal("funding exactly at -0.0002 threshold must be allowed")
	}
	if !isShortFundingBlocked(-0.00021, -0.0002) {
		t.Fatal("funding -0.00021 < -0.0002 must be blocked")
	}
	if isShortFundingBlocked(-0.001, 0) {
		t.Fatal("non-negative threshold must disable funding filter")
	}

	// 4h settlement prints (6 prints in 24h)
	pts4h := make([]market.FundingPoint, 8)
	for i := range pts4h {
		pts4h[i] = market.FundingPoint{Time: t0.Add(-time.Duration(7-i) * 4 * time.Hour).UnixMilli(), Rate: -0.00005}
	}
	sum4h, ok := trailingDailyFundingRate(pts4h, now)
	if !ok || math.Abs(sum4h-(-0.0003)) > 1e-12 {
		t.Fatalf("4h 24h funding sum = (%v, %v), want (-0.0003, true)", sum4h, ok)
	}

	// Stale prints (>24h old) -> ok=false
	stale := []market.FundingPoint{{Time: now.Add(-25 * time.Hour).UnixMilli(), Rate: 0.0001}}
	if _, ok := trailingDailyFundingRate(stale, now); ok {
		t.Fatal("stale funding history (>24h old) must return ok=false")
	}
}

func TestExtremeFearShortBrake(t *testing.T) {
	if !isExtremeFearShortBlocked(10, 6) || !isExtremeFearShortBlocked(10, 9) {
		t.Fatal("F&G 6 and 9 must be blocked under ShortMinFearGreed=10")
	}
	if isExtremeFearShortBlocked(10, 10) || isExtremeFearShortBlocked(10, 12) {
		t.Fatal("F&G 10 and 12 must be allowed under ShortMinFearGreed=10")
	}
	if isExtremeFearShortBlocked(-1, 5) {
		t.Fatal("negative ShortMinFearGreed must disable extreme-fear floor")
	}
}

func TestShortChaseGuard(t *testing.T) {
	// Daily close 60, ATR 4 -> 1.0xATR drop floor is 56.
	if isIntradayChaseTooFarForSide("short", 58.4, 60, 4) {
		t.Fatal("-0.40xATR drop must be allowed")
	}
	if !isIntradayChaseTooFarForSide("short", 55.5, 60, 4) {
		t.Fatal("-1.125xATR plunge below daily close must be blocked")
	}
	if isIntradayChaseTooFarForSide("short", 62.0, 60, 4) {
		t.Fatal("bounce above daily close is a better short fill, never a chase")
	}
}

func TestChandelierStopAndTightenForShort(t *testing.T) {
	bars := []market.Kline{
		{Close: 50, CloseTime: 500},  // before entry: ignored
		{Close: 90, CloseTime: 1500}, // best low close since entry
		{Close: 95, CloseTime: 2500},
	}
	// Short entry at 100, ATR 4, mult 2.5 -> best low close 90 + 2.5*4 = 100.
	if got := chandelierStopForSide("short", bars, 1000, 100, 4, 2.5); got != 100 {
		t.Fatalf("short chandelier stop = %v, want 100", got)
	}
	// Before any close after entry -> entry 100 + 10 = 110.
	if got := chandelierStopForSide("short", bars[:1], 1000, 100, 4, 2.5); got != 110 {
		t.Fatalf("short initial stop = %v, want 110", got)
	}

	// Ratcheting downward only + 0.1% debounce:
	if !shouldTightenDailyStop("short", 0, 110, false) {
		t.Fatal("missing short resting stop must always be placed")
	}
	if shouldTightenDailyStop("short", 110, 112, true) {
		t.Fatal("short stop must NEVER be raised")
	}
	if shouldTightenDailyStop("short", 110.0, 109.95, true) {
		t.Fatal("sub-0.1% tick-rounding decrease must not churn short stop")
	}
	if !shouldTightenDailyStop("short", 110.0, 105.0, true) {
		t.Fatal("material downward stop ratchet must replace short stop")
	}
}

func TestShortSlotCapRespectsBothShortMaxAndTotalMax(t *testing.T) {
	cfg := store.DailyTrendConfig{MaxPositions: 5, ShortMaxPositions: 3}
	if got := shortEntrySlots(cfg, 2, 0); got != 3 {
		t.Fatalf("2 legacy longs, 0 shorts -> got %d slots, want 3", got)
	}
	if got := shortEntrySlots(cfg, 4, 0); got != 1 {
		t.Fatalf("4 legacy longs, 0 shorts -> got %d slots, want 1 (total cap)", got)
	}
	if got := shortEntrySlots(cfg, 4, 2); got != 1 {
		t.Fatalf("2 longs + 2 shorts -> got %d slots, want 1 (total cap)", got)
	}
	if got := shortEntrySlots(cfg, 3, 3); got != 0 {
		t.Fatalf("3 open shorts -> got %d slots, want 0 (ShortMaxPositions cap)", got)
	}
}

func TestSmallAccount155ShortSizingSkipsBTCAllowsMajors(t *testing.T) {
	equity := 156.0
	baseRisk := 0.02
	mult := 2.5
	capRisk := dailyTrendFloorRiskCap(baseRisk, baseRisk, 1.0) // 4.0%

	// BTCUSDT: price 47278, ATR 3112, minNotional 50 -> floor $52.5 risks 5.54% > 4.0% -> SKIP
	if _, ok := dailyTrendSizedNotionalWithCap(equity, baseRisk, capRisk, 47278, 3112, mult, 50); ok {
		t.Fatal("BTCUSDT $52.5 floor risks 5.54% on $156 account and must be skipped")
	}
	// ETHUSDT: price 1562, ATR 106.4, minNotional 20 -> floor $21 risks 2.29% <= 4.0% -> OPEN at $21
	if n, ok := dailyTrendSizedNotionalWithCap(equity, baseRisk, capRisk, 1562, 106.4, mult, 20); !ok || math.Abs(n-21.0) > 1e-9 {
		t.Fatalf("ETHUSDT on $156 account: got (%v, %v), want (21.0, true)", n, ok)
	}
	// SOLUSDT: price 60.36, ATR 4.23, minNotional 10 -> raw ~$17.81 >= $10.5 -> OPEN at raw size
	if n, ok := dailyTrendSizedNotionalWithCap(equity, baseRisk, capRisk, 60.36, 4.23, mult, 10); !ok || n < 17 || n > 19 {
		t.Fatalf("SOLUSDT on $156 account: got (%v, %v), want (~17.81, true)", n, ok)
	}
	// LINKUSDT: price 7.999, ATR 0.525, minNotional 20 -> floor $21 risks 2.21% <= 4.0% -> OPEN at $21
	if n, ok := dailyTrendSizedNotionalWithCap(equity, baseRisk, capRisk, 7.999, 0.525, mult, 20); !ok || math.Abs(n-21.0) > 1e-9 {
		t.Fatalf("LINKUSDT on $156 account: got (%v, %v), want (21.0, true)", n, ok)
	}
}

func TestOpenShortAndRollbackOnStopFailure(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.AltcoinMaxLeverage = 5
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 1.0
	dt := (store.DailyTrendConfig{Enabled: true, BearRegime: "short_majors", RiskPerTrade: 0.02, ShortATRMultiple: 2.5}).WithDefaults()

	// Happy path: OpenShort + resting SHORT stop ABOVE entry.
	mock := &fakeDailyTrendTrader{prices: map[string]float64{"SOLUSDT": 60.0}}
	at := &AutoTrader{
		trader:                mock,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	avail := 150.0
	rec := &store.DecisionRecord{}
	ok := at.openDailyTrendPosition("SOLUSDT", "short", 60.5, 4.0, "short breakdown", dt, 0.04, nil, 156.0, &avail, func(string, ...interface{}) {}, rec)
	if !ok {
		t.Fatalf("expected short open to succeed, record=%+v", rec.Decisions)
	}
	if len(mock.openShortCalls) != 1 || len(mock.setStopCalls) != 1 {
		t.Fatalf("expected 1 OpenShort and 1 SetStopLoss, got open=%d stop=%d", len(mock.openShortCalls), len(mock.setStopCalls))
	}
	sc := mock.setStopCalls[0]
	if sc.positionSide != "SHORT" || math.Abs(sc.stopPrice-70.0) > 1e-9 {
		t.Fatalf("short stop = %+v, want positionSide=SHORT stopPrice=70.0 (60 + 2.5*4)", sc)
	}
	if len(rec.Decisions) != 1 || rec.Decisions[0].Action != "open_short" || !rec.Decisions[0].Success {
		t.Fatalf("unexpected decision record: %+v", rec.Decisions)
	}

	// Rollback path: if SetStopLoss fails, CloseShort must be called with exact opened quantity (NOT 0).
	mockFail := &fakeDailyTrendTrader{
		prices:     map[string]float64{"SOLUSDT": 60.0},
		setStopErr: errors.New("-2021 order would immediately trigger"),
	}
	atFail := &AutoTrader{
		trader:                mockFail,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	avail2 := 150.0
	rec2 := &store.DecisionRecord{}
	if atFail.openDailyTrendPosition("SOLUSDT", "short", 60.5, 4.0, "short breakdown", dt, 0.04, nil, 156.0, &avail2, func(string, ...interface{}) {}, rec2) {
		t.Fatal("open must fail and roll back when SetStopLoss returns error")
	}
	if len(mockFail.closeShortCalls) != 1 || mockFail.closeShortCalls[0].quantity <= 0 ||
		math.Abs(mockFail.closeShortCalls[0].quantity-mockFail.openShortCalls[0].quantity) > 1e-12 {
		t.Fatalf("rollback CloseShort must pass exact opened quantity (not 0), got open=%+v close=%+v",
			mockFail.openShortCalls, mockFail.closeShortCalls)
	}
}

func TestManageShortPositionTrailingCrossedAndBullFlip(t *testing.T) {
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
	entryTime := now.Add(-5 * 24 * time.Hour).UnixMilli()
	dt := (store.DailyTrendConfig{Enabled: true, BearRegime: "short_majors", ATRDays: 3, ShortATRMultiple: 2.5, MaxHoldDays: 60, BreakevenR: -1}).WithDefaults()

	// Bars with constant range ±2 -> Wilder ATR = 4. Lowest close after entry is 80 -> stop = 80 + 2.5*4 = 90.
	bars := []market.Kline{
		{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 4000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 3000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 2000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 1000},
		{High: 82, Low: 78, Close: 80, CloseTime: entryTime + 1000},
		{High: 87, Low: 83, Close: 85, CloseTime: entryTime + 2000},
	}
	atr := wilderATR(bars, 3)
	wantStop := 80 + 2.5*atr

	// 1. Existing resting stop higher than wantStop -> ratchets downward.
	mock := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"SOLUSDT": {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantStop + 5.0}},
		},
	}
	at := &AutoTrader{trader: mock}
	pos := kernel.PositionInfo{Symbol: "SOLUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryTime}
	rec := &store.DecisionRecord{}
	closed := at.manageDailyTrendPosition(pos, dt, now, func(string) ([]market.Kline, error) { return bars, nil }, func(string, ...interface{}) {}, rec)
	if closed || len(mock.cancelStopSymbols) != 1 || len(mock.setStopCalls) != 1 {
		t.Fatalf("expected downward short stop update, closed=%v cancels=%v stops=%+v", closed, mock.cancelStopSymbols, mock.setStopCalls)
	}
	if mock.setStopCalls[0].positionSide != "SHORT" || math.Abs(mock.setStopCalls[0].stopPrice-wantStop) > 1e-9 {
		t.Fatalf("got stop %+v, want SHORT @ %.6f", mock.setStopCalls[0], wantStop)
	}

	// 2. Existing stop already lower than wantStop -> must NOT raise stop.
	mockNoRaise := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"SOLUSDT": {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantStop - 2.0}},
		},
	}
	atNoRaise := &AutoTrader{trader: mockNoRaise}
	atNoRaise.manageDailyTrendPosition(pos, dt, now, func(string) ([]market.Kline, error) { return bars, nil }, func(string, ...interface{}) {}, rec)
	if len(mockNoRaise.cancelStopSymbols) != 0 || len(mockNoRaise.setStopCalls) != 0 {
		t.Fatalf("short stop must never be raised: cancels=%v stops=%+v", mockNoRaise.cancelStopSymbols, mockNoRaise.setStopCalls)
	}

	// 3. Candidate stop <= MarkPrice -> market-close via CloseShort WITHOUT cancelling old stop first.
	mockCross := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"SOLUSDT": {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantStop + 10.0}},
		},
	}
	atCross := &AutoTrader{trader: mockCross}
	posCross := pos
	posCross.MarkPrice = wantStop + 1.0 // price bounced above wanted short stop
	recCross := &store.DecisionRecord{}
	if !atCross.manageDailyTrendPosition(posCross, dt, now, func(string) ([]market.Kline, error) { return bars, nil }, func(string, ...interface{}) {}, recCross) {
		t.Fatal("crossed short stop must close position at market")
	}
	if len(mockCross.cancelStopSymbols) != 0 || len(mockCross.closeShortCalls) != 1 {
		t.Fatalf("crossed short stop must call CloseShort directly without stranding old stop: cancels=%v closes=%+v",
			mockCross.cancelStopSymbols, mockCross.closeShortCalls)
	}
	if len(recCross.Decisions) != 1 || recCross.Decisions[0].Action != "close_short" || !recCross.Decisions[0].Success {
		t.Fatalf("unexpected crossed-stop decision: %+v", recCross.Decisions)
	}

	// 4. MaxHoldDays closes short via CloseShort.
	mockHold := &fakeDailyTrendTrader{}
	atHold := &AutoTrader{trader: mockHold}
	posOld := pos
	posOld.UpdateTime = now.Add(-61 * 24 * time.Hour).UnixMilli()
	if !atHold.manageDailyTrendPosition(posOld, dt, now, func(string) ([]market.Kline, error) { return bars, nil }, func(string, ...interface{}) {}, &store.DecisionRecord{}) {
		t.Fatal("short held past MaxHoldDays must close at market")
	}
	if len(mockHold.closeShortCalls) != 1 {
		t.Fatalf("expected 1 CloseShort for MaxHoldDays, got %+v", mockHold.closeShortCalls)
	}

	// 5. Bull-flip close records close_short and calls CloseShort.
	mockFlip := &fakeDailyTrendTrader{}
	atFlip := &AutoTrader{trader: mockFlip}
	recFlip := &store.DecisionRecord{}
	if !atFlip.closeDailyTrendPosition(pos, "bull_flip (BTC > EMA50)", func(string, ...interface{}) {}, recFlip) {
		t.Fatal("bull_flip close must succeed")
	}
	if len(mockFlip.closeShortCalls) != 1 || len(recFlip.Decisions) != 1 || recFlip.Decisions[0].Action != "close_short" {
		t.Fatalf("bull_flip unexpected calls/decisions: closes=%+v decisions=%+v", mockFlip.closeShortCalls, recFlip.Decisions)
	}
}

// Regression for $153.62 small-account short dry-run: coarse exchange stepSize
// (BNBUSDT 0.01 = ~$4.42, AVAXUSDT 1 = ~$5.58) can round a 10.50 USDT floor
// order down below Binance's 10 USDT CheckMinNotional floor (e.g. BNB 0.02 = $8.85,
// AVAX 2 @ $4.50 = $9.00). openDailyTrendPosition must step up to the smallest
// step-aligned quantity clearing minNotional when it stays within risk/margin caps,
// and skip cleanly when stepping up would violate maxFloorRisk.
func TestOpenDailyTrendShortStepSizeCeilingPreventsMinNotionalReject(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.AltcoinMaxLeverage = 5
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 1.5
	dt := (store.DailyTrendConfig{
		Enabled:          true,
		BearRegime:       "short_majors",
		RiskPerTrade:     0.01, // caution 0.5x on 2% base risk
		ShortATRMultiple: 2.5,
	}).WithDefaults()

	// 1. BNBUSDT @ $442.47, stepSize=0.01 (prec=2), 2.5*ATR = 15% -> rawNotional = $10.24 -> floor $10.50 ->
	//    unaligned qty 0.02373 rounds to 0.02 ($8.85 < $10). Must step up to 0.03 ($13.27, risk 1.30% <= 2%).
	mockBNB := &fakeDailyTrendTrader{
		prices:   map[string]float64{"BNBUSDT": 442.47},
		stepPrec: map[string]int{"BNBUSDT": 2},
	}
	atBNB := &AutoTrader{
		trader:                mockBNB,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	availBNB := 149.64
	recBNB := &store.DecisionRecord{}
	atrBNB := 442.47 * 0.15 / 2.5
	if !atBNB.openDailyTrendPosition("BNBUSDT", "short", 443.0, atrBNB, "short breakdown [AI weight 0.50x]", dt, 0.02, nil, 153.62, &availBNB, func(string, ...interface{}) {}, recBNB) {
		t.Fatalf("BNBUSDT caution short should step up to 0.03 and open cleanly, decisions=%+v", recBNB.Decisions)
	}
	if len(mockBNB.openShortCalls) != 1 || math.Abs(mockBNB.openShortCalls[0].quantity-0.03) > 1e-9 {
		t.Fatalf("BNBUSDT OpenShort qty = %+v, want 0.03", mockBNB.openShortCalls)
	}
	if len(mockBNB.setStopCalls) != 1 || mockBNB.setStopCalls[0].positionSide != "SHORT" || mockBNB.setStopCalls[0].stopPrice <= 442.47 {
		t.Fatalf("BNBUSDT SetStopLoss = %+v, want SHORT stop above 442.47", mockBNB.setStopCalls)
	}

	// 2. AVAXUSDT @ $4.50, stepSize=1 (prec=0), 2.5*ATR = 15.3% -> floor $10.50 -> qty 2.333 rounds to 2 ($9.00 < $10).
	//    Must step up to 3 ($13.50, risk 1.34% <= 2%).
	mockAVAX := &fakeDailyTrendTrader{
		prices:   map[string]float64{"AVAXUSDT": 4.50},
		stepPrec: map[string]int{"AVAXUSDT": 0},
	}
	atAVAX := &AutoTrader{
		trader:                mockAVAX,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	availAVAX := 149.64
	recAVAX := &store.DecisionRecord{}
	atrAVAX := 4.50 * 0.153 / 2.5
	if !atAVAX.openDailyTrendPosition("AVAXUSDT", "short", 4.52, atrAVAX, "short breakdown [AI weight 0.50x]", dt, 0.02, nil, 153.62, &availAVAX, func(string, ...interface{}) {}, recAVAX) {
		t.Fatalf("AVAXUSDT caution short should step up to 3 and open cleanly, decisions=%+v", recAVAX.Decisions)
	}
	if len(mockAVAX.openShortCalls) != 1 || math.Abs(mockAVAX.openShortCalls[0].quantity-3.0) > 1e-9 {
		t.Fatalf("AVAXUSDT OpenShort qty = %+v, want 3", mockAVAX.openShortCalls)
	}

	// 3. AVAXUSDT @ $8.00, stepSize=1, wide 2.5*ATR = 25% -> 10.50/8.00 = 1.31 rounds to 1 ($8.00 < $10),
	//    next step 2 ($16.00) risks 2.60% > 2.0% caution cap -> must skip cleanly without opening.
	mockSkip := &fakeDailyTrendTrader{
		prices:   map[string]float64{"AVAXUSDT": 8.00},
		stepPrec: map[string]int{"AVAXUSDT": 0},
	}
	atSkip := &AutoTrader{
		trader:                mockSkip,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	availSkip := 149.64
	recSkip := &store.DecisionRecord{}
	atrWide := 8.00 * 0.25 / 2.5
	if atSkip.openDailyTrendPosition("AVAXUSDT", "short", 8.05, atrWide, "short breakdown [AI weight 0.50x]", dt, 0.02, nil, 153.62, &availSkip, func(string, ...interface{}) {}, recSkip) {
		t.Fatal("must skip when step-size ceiling notional exceeds maxFloorRisk")
	}
	if len(mockSkip.openShortCalls) != 0 {
		t.Fatalf("expected 0 OpenShort calls when stepped risk exceeds cap, got %+v", mockSkip.openShortCalls)
	}
}

func TestWeightedAIReviewShortFlowsIntoOpenShort(t *testing.T) {
	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.AltcoinMaxLeverage = 5
	cfg.RiskControl.BTCETHMaxLeverage = 10
	cfg.RiskControl.AltcoinMaxPositionValueRatio = 1.5
	cfg.RiskControl.BTCETHMaxPositionValueRatio = 3.0
	dt := (store.DailyTrendConfig{
		Enabled:          true,
		BearRegime:       "short_majors",
		AIReview:         "weighted",
		RiskPerTrade:     0.02,
		ShortATRMultiple: 2.5,
		MaxPositions:     5,
	}).WithDefaults()

	cands := []dailyCandidate{
		{symbol: "XRPUSDT", side: "short", closePrice: 0.74, atr: 0.0445, strength: 0.02, reason: "short breakdown"},
		{symbol: "AVAXUSDT", side: "short", closePrice: 5.58, atr: 0.3418, strength: 0.015, reason: "short breakdown"},
		{symbol: "SOLUSDT", side: "short", closePrice: 57.18, atr: 3.84, strength: 0.012, reason: "short breakdown"},
	}
	verdicts := map[string]reviewVerdict{
		"XRPUSDT":  {Action: "approve", Confidence: 80, Reasoning: "clean breakdown"},
		"AVAXUSDT": {Action: "caution", Confidence: 70, Reasoning: "negative funding"},
		"SOLUSDT":  {Action: "reject", Confidence: 85, Reasoning: "major bullish catalyst"},
	}

	mock := &fakeDailyTrendTrader{
		prices:   map[string]float64{"XRPUSDT": 0.7405, "AVAXUSDT": 5.583, "SOLUSDT": 57.18},
		stepPrec: map[string]int{"XRPUSDT": 1, "AVAXUSDT": 0, "SOLUSDT": 2},
	}
	at := &AutoTrader{
		trader:                mock,
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		positionFirstSeenTime: map[string]int64{},
	}
	rec := &store.DecisionRecord{}
	logf := func(string, ...interface{}) {}

	kept, weights := at.applyWeightedReviewVerdicts(cands, nil, verdicts, nil, dt, logf, rec)
	if len(kept) != 2 || kept[0].symbol != "XRPUSDT" || kept[0].side != "short" || kept[1].symbol != "AVAXUSDT" || kept[1].side != "short" {
		t.Fatalf("unexpected kept short candidates: %+v", kept)
	}
	if weights["XRPUSDT"] != 1.0 || weights["AVAXUSDT"] != 0.5 {
		t.Fatalf("unexpected AI weights: %+v", weights)
	}

	ctx := &kernel.Context{Account: kernel.AccountInfo{TotalEquity: 153.62, AvailableBalance: 149.64}}
	at.openDailyBreakouts(ctx, dt, dt.RiskPerTrade, 3, nil, weights, kept, logf, rec)

	if len(mock.openLongCalls) != 0 {
		t.Fatalf("expected 0 OpenLong calls for short candidates, got %+v", mock.openLongCalls)
	}
	if len(mock.openShortCalls) != 2 || len(mock.setStopCalls) != 2 {
		t.Fatalf("expected 2 OpenShort and 2 SetStopLoss calls, got open=%+v stop=%+v", mock.openShortCalls, mock.setStopCalls)
	}
	// XRP approve (1.0x): ~20.4 USDT -> ~27.6 XRP, SHORT stop above 0.7405.
	if mock.openShortCalls[0].symbol != "XRPUSDT" || mock.openShortCalls[0].leverage != 5 || mock.setStopCalls[0].positionSide != "SHORT" || mock.setStopCalls[0].stopPrice <= 0.7405 {
		t.Fatalf("XRPUSDT short mismatch: open=%+v stop=%+v", mock.openShortCalls[0], mock.setStopCalls[0])
	}
	// AVAX caution (0.5x): ~10.50 USDT floor -> ~1.88 AVAX (formats to 2 = $11.17), SHORT stop above 5.583.
	if mock.openShortCalls[1].symbol != "AVAXUSDT" || mock.openShortCalls[1].leverage != 5 || mock.setStopCalls[1].positionSide != "SHORT" || mock.setStopCalls[1].stopPrice <= 5.583 {
		t.Fatalf("AVAXUSDT short mismatch: open=%+v stop=%+v", mock.openShortCalls[1], mock.setStopCalls[1])
	}
	if mock.openShortCalls[1].quantity*5.583 > 12.0 {
		t.Fatalf("AVAXUSDT caution notional %.2f should reflect 0.5x floor (~10.50), not full 1.0x (~20)", mock.openShortCalls[1].quantity*5.583)
	}
}

func TestBuildTradingContextDailyTrendSkipsLegacyFetches(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "daily_trend_ctx.db"))
	if err != nil {
		t.Fatalf("create temp store: %v", err)
	}
	defer st.Close()

	dbEntryTime := time.Date(2026, 12, 18, 0, 1, 5, 0, time.UTC).UnixMilli()
	if err := st.Position().CreateOpenPosition(&store.TraderPosition{
		TraderID:   "dt-trader",
		Symbol:     "SOLUSDT",
		Side:       "SHORT",
		Quantity:   2.0,
		EntryPrice: 60.0,
		EntryTime:  dbEntryTime,
	}); err != nil {
		t.Fatalf("seed open position: %v", err)
	}

	cfg := store.GetDefaultStrategyConfig("en")
	cfg.RiskControl.DailyTrend = &store.DailyTrendConfig{Enabled: true}
	cfg.RiskControl.BTCETHMaxLeverage = 5
	cfg.RiskControl.AltcoinMaxLeverage = 3
	// Turn ON every legacy AI data source that used to delay daily-trend cycles
	// by 7.5+ minutes (candidate coins, quant/OI/NetFlow/Price rankings,
	// sentiment, valuation). None of these should execute in daily-trend mode.
	cfg.CoinSource.SourceType = "static"
	cfg.CoinSource.StaticCoins = []string{"BTCUSDT", "ETHUSDT"}
	cfg.Indicators.EnableQuantData = true
	cfg.Indicators.EnableOIRanking = true
	cfg.Indicators.EnableNetFlowRanking = true
	cfg.Indicators.EnablePriceRanking = true
	cfg.SentimentConfig.EnableFearGreedIndex = true
	cfg.DecisionWeights.ValuationWeight = 20

	exchangeCreatedTime := time.Date(2026, 12, 19, 0, 1, 5, 0, time.UTC).UnixMilli()
	mock := &fakeDailyTrendTrader{
		balance: map[string]interface{}{
			"totalWalletBalance":    150.0,
			"totalUnrealizedProfit": 12.5,
			"availableBalance":      120.0,
			"totalEquity":           162.5,
		},
		positions: []map[string]interface{}{
			{
				"symbol":           "SOLUSDT",
				"side":             "short",
				"entryPrice":       60.0,
				"markPrice":        55.0,
				"positionAmt":      -2.0, // negative short quantity from exchange
				"unRealizedProfit": 10.0,
				"liquidationPrice": 85.0,
				"leverage":         5.0,
				"createdTime":      int64(1700000000000), // DB EntryTime must take priority
			},
			{
				"symbol":           "ETHUSDT",
				"side":             "long",
				"entryPrice":       2000.0,
				"markPrice":        2050.0,
				"positionAmt":      0.05,
				"unRealizedProfit": 2.5,
				"liquidationPrice": 1600.0,
				"leverage":         5.0,
				"createdTime":      exchangeCreatedTime, // Priority 2: no DB row
			},
			{
				"symbol":           "AVAXUSDT",
				"side":             "short",
				"entryPrice":       20.0,
				"markPrice":        19.0,
				"positionAmt":      -1.0,
				"unRealizedProfit": 1.0,
				"liquidationPrice": 28.0,
				"leverage":         4.0,
				// No DB row and no createdTime -> Priority 3: positionFirstSeenTime
			},
			{
				"symbol":           "BTCUSDT",
				"side":             "long",
				"entryPrice":       90000.0,
				"markPrice":        91000.0,
				"positionAmt":      0.0, // closed ghost position -> must be skipped
				"unRealizedProfit": 0.0,
				"liquidationPrice": 0.0,
				"leverage":         5.0,
			},
		},
	}

	at := &AutoTrader{
		id:                    "dt-trader",
		name:                  "daily-trend-test",
		exchange:              "binance",
		trader:                mock,
		store:                 st,
		strategyEngine:        kernel.NewStrategyEngine(&cfg),
		config:                AutoTraderConfig{StrategyConfig: &cfg},
		initialBalance:        100.0,
		startTime:             time.Now().Add(-125 * time.Minute),
		callCount:             7,
		positionFirstSeenTime: map[string]int64{"DOGEUSDT_long": 12345},
		peakPnLCache:          map[string]float64{"DOGEUSDT_long": 9.9, "SOLUSDT_short": 18.5},
		lastATRCache:          map[string]float64{},
	}

	start := time.Now()
	ctx, err := at.buildTradingContext()
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("buildTradingContext() failed: %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("daily-trend buildTradingContext took %v; expected near-instant without external fetches", elapsed)
	}

	// Verify metadata and leverage.
	if ctx.CurrentTime == "" || ctx.CallCount != 7 || ctx.RuntimeMinutes < 124 {
		t.Fatalf("unexpected context metadata: time=%q callCount=%d runtime=%d", ctx.CurrentTime, ctx.CallCount, ctx.RuntimeMinutes)
	}
	if ctx.BTCETHLeverage != 5 || ctx.AltcoinLeverage != 3 {
		t.Fatalf("unexpected leverages: btcEth=%d alt=%d", ctx.BTCETHLeverage, ctx.AltcoinLeverage)
	}

	// Verify Account metrics (including fields read by saveEquitySnapshot and runDailyTrendCycle).
	// MarginUsed: SOL=(2*55)/5=22, ETH=(0.05*2050)/5=20.5, AVAX=(1*19)/4=4.75 -> total 47.25
	wantMarginUsed := 47.25
	wantMarginPct := (wantMarginUsed / 162.5) * 100
	if ctx.Account.TotalEquity != 162.5 || ctx.Account.AvailableBalance != 120.0 ||
		ctx.Account.UnrealizedPnL != 12.5 || ctx.Account.TotalPnL != 62.5 ||
		math.Abs(ctx.Account.TotalPnLPct-62.5) > 1e-9 ||
		ctx.Account.PositionCount != 3 ||
		math.Abs(ctx.Account.MarginUsed-wantMarginUsed) > 1e-9 ||
		math.Abs(ctx.Account.MarginUsedPct-wantMarginPct) > 1e-9 {
		t.Fatalf("unexpected account info: %+v", ctx.Account)
	}

	// Verify Positions enrichment and ghost filtering.
	if len(ctx.Positions) != 3 {
		t.Fatalf("got %d positions, want 3 (ghost skipped): %+v", len(ctx.Positions), ctx.Positions)
	}
	sol := ctx.Positions[0]
	if sol.Symbol != "SOLUSDT" || sol.Side != "short" || sol.Quantity != 2.0 ||
		sol.UpdateTime != dbEntryTime || sol.PeakPnLPct != 18.5 || math.Abs(sol.MarginUsed-22.0) > 1e-9 {
		t.Fatalf("unexpected SOLUSDT position: %+v", sol)
	}
	eth := ctx.Positions[1]
	if eth.Symbol != "ETHUSDT" || eth.UpdateTime != exchangeCreatedTime {
		t.Fatalf("unexpected ETHUSDT position (want exchange createdTime %d): %+v", exchangeCreatedTime, eth)
	}
	avax := ctx.Positions[2]
	if avax.Symbol != "AVAXUSDT" || avax.Quantity != 1.0 || avax.UpdateTime == 0 ||
		at.positionFirstSeenTime["AVAXUSDT_short"] != avax.UpdateTime {
		t.Fatalf("unexpected AVAXUSDT fallback positionFirstSeenTime: pos=%+v map=%+v", avax, at.positionFirstSeenTime)
	}

	// Verify stale closed position keys were pruned from local caches.
	if _, exists := at.positionFirstSeenTime["DOGEUSDT_long"]; exists {
		t.Fatalf("stale DOGEUSDT_long was not pruned from positionFirstSeenTime")
	}
	if _, exists := at.peakPnLCache["DOGEUSDT_long"]; exists {
		t.Fatalf("stale DOGEUSDT_long was not pruned from peakPnLCache")
	}

	// Verify ALL legacy AI/quant/kline/sentiment fetches were skipped.
	if len(at.lastATRCache) != 0 {
		t.Fatalf("expected lastATRCache to stay empty in daily-trend mode, got %+v", at.lastATRCache)
	}
	if len(ctx.CandidateCoins) != 0 || len(ctx.QuantDataMap) != 0 ||
		ctx.OIRankingData != nil || ctx.NetFlowRankingData != nil || ctx.PriceRankingData != nil ||
		ctx.SentimentData != nil || ctx.ValuationData != nil || ctx.DecisionWeights != nil ||
		len(ctx.RecentOrders) != 0 || ctx.TradingStats != nil {
		t.Fatalf("expected legacy AI context fields to be skipped, got candidates=%d quant=%d oi=%v netflow=%v price=%v sentiment=%v val=%v weights=%v orders=%d stats=%v",
			len(ctx.CandidateCoins), len(ctx.QuantDataMap), ctx.OIRankingData != nil, ctx.NetFlowRankingData != nil,
			ctx.PriceRankingData != nil, ctx.SentimentData != nil, ctx.ValuationData != nil, ctx.DecisionWeights != nil,
			len(ctx.RecentOrders), ctx.TradingStats != nil)
	}

	// Verify saveEquitySnapshot succeeds cleanly with the daily-trend context.
	at.saveEquitySnapshot(ctx)

	// Verify daily-trend context still works when strategyEngine is nil.
	at.strategyEngine = nil
	ctxNoEngine, err := at.buildTradingContext()
	if err != nil || ctxNoEngine.Account.TotalEquity != 162.5 || len(ctxNoEngine.Positions) != 3 {
		t.Fatalf("buildTradingContext with nil strategyEngine failed: ctx=%+v err=%v", ctxNoEngine, err)
	}
}

func TestShortBreakoutDays15TriggersWhen20DoesNot(t *testing.T) {
	dayClose := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	now := dayClose.Add(2 * time.Minute)

	// 60 daily bars in a downtrend (EMA50 well above 70).
	// Bar 41 (18 days prior to bar 59) closed at 68.0 -> blocks a 20-day breakdown at 70.0,
	// while the prior 15 bars (bars 44..58) all closed >= 72.0 -> triggers a 15-day breakdown!
	bars := make([]market.Kline, 60)
	for i := 0; i < 44; i++ {
		c := 110.0 - 0.5*float64(i)
		if i == 41 {
			c = 68.0 // deeper low 18 days ago (inside 20d window, outside 15d window)
		}
		bars[i] = market.Kline{Open: c, High: c + 2, Low: c - 2, Close: c, CloseTime: dayClose.Add(-time.Duration(59-i) * 24 * time.Hour).UnixMilli()}
	}
	for i := 44; i < 59; i++ {
		c := 74.0 - 0.1*float64(i-44) // closes 74.0 down to 72.6 (all > 70.0)
		bars[i] = market.Kline{Open: c, High: c + 2, Low: c - 2, Close: c, CloseTime: dayClose.Add(-time.Duration(59-i) * 24 * time.Hour).UnixMilli()}
	}
	bars[59] = market.Kline{Open: 73.0, High: 73.5, Low: 69.5, Close: 70.0, CloseTime: dayClose.UnixMilli()}

	at := &AutoTrader{}
	barFn := func(sym string) ([]market.Kline, error) { return bars, nil }
	fundFn := func(sym string, limit int) ([]market.FundingPoint, error) {
		return []market.FundingPoint{{Time: dayClose.UnixMilli(), Rate: 0.0001}}, nil
	}

	// Default ShortBreakoutDays=15 (BreakoutDays stays 20 for longs): must trigger and log "15-day low".
	cfg15 := (store.DailyTrendConfig{
		Enabled:      true,
		BearRegime:   "short_majors",
		ShortSymbols: []string{"BNBUSDT"},
	}).WithDefaults()
	if cfg15.BreakoutDays != 20 || cfg15.ShortBreakoutDays != 15 {
		t.Fatalf("unexpected defaults: long=%d short=%d", cfg15.BreakoutDays, cfg15.ShortBreakoutDays)
	}
	cands15 := at.findDailyShortSignals(cfg15, dayClose, now, map[string]bool{}, barFn, fundFn, func(string, ...interface{}) {})
	if len(cands15) != 1 || cands15[0].symbol != "BNBUSDT" || !strings.Contains(cands15[0].reason, "15-day low") {
		t.Fatalf("expected 15-day breakdown signal with '15-day low' log, got %+v", cands15)
	}

	// Explicit ShortBreakoutDays=20: bar 41 (68.0) blocks 70.0 -> 0 signals.
	cfg20 := cfg15
	cfg20.ShortBreakoutDays = 20
	cands20 := at.findDailyShortSignals(cfg20, dayClose, now, map[string]bool{}, barFn, fundFn, func(string, ...interface{}) {})
	if len(cands20) != 0 {
		t.Fatalf("expected 20-day breakdown to be blocked by 18-day-old low 68.0, got %+v", cands20)
	}

	// Explicit ShortBreakoutDays=10 override: must trigger and log "10-day low".
	cfg10 := cfg15
	cfg10.ShortBreakoutDays = 10
	cands10 := at.findDailyShortSignals(cfg10, dayClose, now, map[string]bool{}, barFn, fundFn, func(string, ...interface{}) {})
	if len(cands10) != 1 || !strings.Contains(cands10[0].reason, "10-day low") {
		t.Fatalf("expected 10-day override to log '10-day low', got %+v", cands10)
	}
}

func TestDailyTrendBreakevenRatchetLongAndShort(t *testing.T) {
	now := time.Date(2026, 12, 20, 2, 0, 0, 0, time.UTC)
	entryTime := now.Add(-4 * 24 * time.Hour).UnixMilli()

	// Helper: 5 pre-entry bars at close=100, range ±2 -> Wilder ATR(3) = 4.0.
	preEntryBars := func() []market.Kline {
		return []market.Kline{
			{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 5000},
			{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 4000},
			{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 3000},
			{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 2000},
			{High: 102, Low: 98, Close: 100, CloseTime: entryTime - 1000},
		}
	}

	// 1. LONG: entry=100, entryATR=4, baseATRMult=3 -> 1R=12.
	// Post-entry close hits 113 (+1.08R >= +1.0R) with huge range expanding current ATR,
	// so plain chandelier sits well below entry, while +1.0R BE lock lifts stop to 100.2.
	longBars := append(preEntryBars(),
		market.Kline{High: 120, Low: 98, Close: 113, CloseTime: entryTime + 1000}, // TR=22
		market.Kline{High: 118, Low: 100, Close: 108, CloseTime: entryTime + 2000}, // TR=18
	)
	longATR := wilderATR(longBars, 3)
	plainLong := chandelierStopForSide("long", longBars, entryTime, 100, longATR, 3.0)
	if plainLong >= 100 {
		t.Fatalf("test setup broken: expected plain chandelier below entry under ATR expansion, got %.4f", plainLong)
	}
	candLong, appliedLong := chandelierStopWithBreakeven("long", longBars, entryTime, 100, longATR, 3.0, 3, 3.0, 1.0)
	if !appliedLong || math.Abs(candLong-100.2) > 1e-9 {
		t.Fatalf("LONG +1.0R BE lock: got (%.6f, %v), want (100.2, true)", candLong, appliedLong)
	}
	// End-to-end manageDailyTrendPosition lifts resting stop to 100.2 and logs BE lock.
	mockLong := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"ICNTUSDT": {{Symbol: "ICNTUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 88.0}},
		},
	}
	atLong := &AutoTrader{trader: mockLong}
	dt := (store.DailyTrendConfig{Enabled: true, ATRDays: 3, ATRMultiple: 3.0, ShortATRMultiple: 2.5, MaxHoldDays: 60, BreakevenR: 1.0}).WithDefaults()
	var longLogs []string
	closed := atLong.manageDailyTrendPosition(
		kernel.PositionInfo{Symbol: "ICNTUSDT", Side: "long", EntryPrice: 100, MarkPrice: 108, Quantity: 1, UpdateTime: entryTime},
		dt, now, func(string) ([]market.Kline, error) { return longBars, nil },
		func(f string, args ...interface{}) { longLogs = append(longLogs, fmt.Sprintf(f, args...)) },
		&store.DecisionRecord{},
	)
	if closed || len(mockLong.setStopCalls) != 1 || math.Abs(mockLong.setStopCalls[0].stopPrice-100.2) > 1e-9 {
		t.Fatalf("LONG manageDailyTrendPosition BE stop: closed=%v stops=%+v", closed, mockLong.setStopCalls)
	}
	if len(longLogs) == 0 || !strings.Contains(longLogs[0], "breakeven lock +0.2% after +1.0R move") {
		t.Fatalf("expected breakeven lock log, got %v", longLogs)
	}

	// 2. SHORT: entry=100, entryATR=4, baseATRMult=2.5 -> 1R=10.
	// Post-entry close drops to 89 (+1.10R >= +1.0R) with expanded ATR so plain chandelier
	// is above entry, while +1.0R BE lock lowers stop to 99.8.
	shortBars := append(preEntryBars(),
		market.Kline{High: 102, Low: 82, Close: 89, CloseTime: entryTime + 1000}, // TR=20
		market.Kline{High: 98, Low: 84, Close: 92, CloseTime: entryTime + 2000}, // TR=14
	)
	shortATR := wilderATR(shortBars, 3)
	plainShort := chandelierStopForSide("short", shortBars, entryTime, 100, shortATR, 2.5)
	if plainShort <= 100 {
		t.Fatalf("test setup broken: expected plain short chandelier above entry under ATR expansion, got %.4f", plainShort)
	}
	candShort, appliedShort := chandelierStopWithBreakeven("short", shortBars, entryTime, 100, shortATR, 2.5, 3, 2.5, 1.0)
	if !appliedShort || math.Abs(candShort-99.8) > 1e-9 {
		t.Fatalf("SHORT +1.0R BE lock: got (%.6f, %v), want (99.8, true)", candShort, appliedShort)
	}
	mockShort := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"SOLUSDT": {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: 110.0}},
		},
	}
	atShort := &AutoTrader{trader: mockShort}
	var shortLogs []string
	closedShort := atShort.manageDailyTrendPosition(
		kernel.PositionInfo{Symbol: "SOLUSDT", Side: "short", EntryPrice: 100, MarkPrice: 92, Quantity: 1, UpdateTime: entryTime},
		dt, now, func(string) ([]market.Kline, error) { return shortBars, nil },
		func(f string, args ...interface{}) { shortLogs = append(shortLogs, fmt.Sprintf(f, args...)) },
		&store.DecisionRecord{},
	)
	if closedShort || len(mockShort.setStopCalls) != 1 || mockShort.setStopCalls[0].positionSide != "SHORT" ||
		math.Abs(mockShort.setStopCalls[0].stopPrice-99.8) > 1e-9 {
		t.Fatalf("SHORT manageDailyTrendPosition BE stop: closed=%v stops=%+v", closedShort, mockShort.setStopCalls)
	}
	if len(shortLogs) == 0 || !strings.Contains(shortLogs[0], "breakeven lock -0.2% after +1.0R move") {
		t.Fatalf("expected short breakeven lock log, got %v", shortLogs)
	}

	// 3. Below +1.0R (e.g. +0.5R like live ICNTUSDT at +0.43R) must NOT move to BE.
	subOneRBars := append(preEntryBars(),
		market.Kline{High: 108, Low: 100, Close: 106, CloseTime: entryTime + 1000}, // +6 = +0.5R < +1.0R
	)
	subATR := wilderATR(subOneRBars, 3)
	plainSub := chandelierStopForSide("long", subOneRBars, entryTime, 100, subATR, 3.0)
	candSub, appliedSub := chandelierStopWithBreakeven("long", subOneRBars, entryTime, 100, subATR, 3.0, 3, 3.0, 1.0)
	if appliedSub || math.Abs(candSub-plainSub) > 1e-9 || candSub >= 100 {
		t.Fatalf("sub-1R trade must NOT trigger BE lock: got (%.6f, %v), want plain (%.6f, false)", candSub, appliedSub, plainSub)
	}

	// 4. AI-tightened mult (2.0x) must STILL measure 1R from baseATRMult (3.0x = 12), not 2.0x (8).
	// Post-entry close=109 is +0.75R of true 3xATR risk (would falsely exceed 1.0R if 2xATR were used).
	aiTightBars := append(preEntryBars(),
		market.Kline{High: 118, Low: 98, Close: 109, CloseTime: entryTime + 1000},
	)
	aiATR := wilderATR(aiTightBars, 3)
	plainAITight := chandelierStopForSide("long", aiTightBars, entryTime, 100, aiATR, 2.0)
	candAITight, appliedAITight := chandelierStopWithBreakeven("long", aiTightBars, entryTime, 100, aiATR, 2.0, 3, 3.0, 1.0)
	if appliedAITight || math.Abs(candAITight-plainAITight) > 1e-9 {
		t.Fatalf("AI-tightened stop must use base 3xATR for 1R: got (%.6f, %v), want plain (%.6f, false)", candAITight, appliedAITight, plainAITight)
	}

	// 5. Strong winner where plain chandelier is already well above BE must keep higher chandelier stop.
	winnerBars := append(preEntryBars(),
		market.Kline{High: 142, Low: 138, Close: 140, CloseTime: entryTime + 1000},
	)
	candWin, appliedWin := chandelierStopWithBreakeven("long", winnerBars, entryTime, 100, 4.0, 3.0, 3, 3.0, 1.0)
	if appliedWin || math.Abs(candWin-128.0) > 1e-9 {
		t.Fatalf("winner stop above BE must never be lowered: got (%.6f, %v), want (128.0, false)", candWin, appliedWin)
	}

	// 6. BreakevenR < 0 disables BE cleanly.
	candDisabled, appliedDisabled := chandelierStopWithBreakeven("long", longBars, entryTime, 100, longATR, 3.0, 3, 3.0, -1)
	if appliedDisabled || math.Abs(candDisabled-plainLong) > 1e-9 {
		t.Fatalf("BreakevenR=-1 must disable BE lock: got (%.6f, %v), want plain (%.6f, false)", candDisabled, appliedDisabled, plainLong)
	}

	// 7. Missing or insufficient pre-entry bars (e.g. entry older than 499-bar window) fall back safely.
	tooFewPre := longBars[3:] // only 2 pre-entry bars (< atrDays+1=4)
	candFew, appliedFew := chandelierStopWithBreakeven("long", tooFewPre, entryTime, 100, longATR, 3.0, 3, 3.0, 1.0)
	if appliedFew || math.Abs(candFew-plainLong) > 1e-9 {
		t.Fatalf("insufficient pre-entry bars must fall back safely: got (%.6f, %v), want plain (%.6f, false)", candFew, appliedFew, plainLong)
	}
	candOld, appliedOld := chandelierStopWithBreakeven("long", longBars, entryTime-999999, 100, longATR, 3.0, 3, 3.0, 1.0)
	if appliedOld || math.Abs(candOld-plainLong) > 1e-9 {
		t.Fatalf("entry older than bar window must fall back safely: got (%.6f, %v), want plain (%.6f, false)", candOld, appliedOld, plainLong)
	}
	candZero, appliedZero := chandelierStopWithBreakeven("long", longBars, 0, 100, longATR, 3.0, 3, 3.0, 1.0)
	if appliedZero || math.Abs(candZero-plainLong) > 1e-9 {
		t.Fatalf("zero entryMs must fall back safely: got (%.6f, %v), want plain (%.6f, false)", candZero, appliedZero, plainLong)
	}
}

// Regression for 2026-12-24 08:01 CST JOEUSDT incident: AI weighted review
// emitted candidate action "caution" (90%) on open LONG JOEUSDT, which used to
// fall through weightedPositionOutcome's default branch into a silent "hold".
// Verifies end-to-end stop tightening for caution/reject on LONG & SHORT
// positions, reverse cross-emissions (tighten/exit/hold) on candidates, and
// explicit warning logs for every mapped or unrecognized verdict.
func TestApplyWeightedReviewVerdictsCrossEnumPositionAndCandidateMapping(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 1, 18, 0, time.UTC)
	entryMs := now.Add(-10 * 24 * time.Hour).UnixMilli()

	// Build JOEUSDT bars matching the live geometry: constant TR = 0.00237 so
	// Wilder ATR(3) = 0.00237, best close since entry = 0.02507 ->
	// 2.0xATR tightened stop = 0.02507 - 2*0.00237 = 0.02033 (vs old 0.02008, +1.25%).
	joeBars := []market.Kline{
		{High: 0.024845, Low: 0.022475, Close: 0.02366, CloseTime: entryMs - 4000},
		{High: 0.024845, Low: 0.022475, Close: 0.02366, CloseTime: entryMs - 3000},
		{High: 0.024845, Low: 0.022475, Close: 0.02366, CloseTime: entryMs - 2000},
		{High: 0.024845, Low: 0.022475, Close: 0.02366, CloseTime: entryMs - 1000},
		{High: 0.02603, Low: 0.02366, Close: 0.02507, CloseTime: entryMs + 1000},  // TR = 0.00237
		{High: 0.02507, Low: 0.02270, Close: 0.02380, CloseTime: entryMs + 2000},  // TR = 0.00237
		{High: 0.02380, Low: 0.02143, Close: 0.02138, CloseTime: entryMs + 3000},  // TR = 0.00237
	}
	joeATR := wilderATR(joeBars, 3)
	wantJoeStop := 0.02507 - 2.0*joeATR // 0.02033

	// SHORT bars: constant range ±2 -> ATR(3)=4, lowest close since entry=80 -> 2.0xATR short stop = 88.
	shortBars := []market.Kline{
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 4000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 3000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 2000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 1000},
		{High: 82, Low: 78, Close: 80, CloseTime: entryMs + 1000},
	}
	wantShortStop := 80 + 2.0*wilderATR(shortBars, 3)

	mock := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"JOEUSDT":  {{Symbol: "JOEUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 0.02008}},
			"ETHUSDT":  {{Symbol: "ETHUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 0.02008}},
			"SOLUSDT":  {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantShortStop + 5.0}},
			"AVAXUSDT": {{Symbol: "AVAXUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantShortStop + 5.0}},
			"ADAUSDT":  {{Symbol: "ADAUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 0.02008}},
			"DOTUSDT":  {{Symbol: "DOTUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: 0.02008}},
		},
	}
	at := &AutoTrader{trader: mock}

	cands := []dailyCandidate{
		{symbol: "BNBUSDT", side: "short"},  // tighten -> caution (0.5x)
		{symbol: "XRPUSDT", side: "short"},  // exit 85% -> reject (0.0x drop)
		{symbol: "LINKUSDT", side: "short"}, // exit 70% -> reject downgraded to 0.5x
		{symbol: "LTCUSDT", side: "long"},   // hold -> approve (1.0x) with warning
		{symbol: "UNIUSDT", side: "long"},   // unknown -> approve (1.0x) with warning
	}
	positions := []kernel.PositionInfo{
		{Symbol: "JOEUSDT", Side: "long", EntryPrice: 0.02366, MarkPrice: 0.0213955, Quantity: 444, UpdateTime: entryMs},
		{Symbol: "ETHUSDT", Side: "long", EntryPrice: 0.02366, MarkPrice: 0.0213955, Quantity: 100, UpdateTime: entryMs},
		{Symbol: "SOLUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "AVAXUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "ADAUSDT", Side: "long", EntryPrice: 0.02366, MarkPrice: 0.0213955, Quantity: 100, UpdateTime: entryMs},
		{Symbol: "DOTUSDT", Side: "long", EntryPrice: 0.02366, MarkPrice: 0.0213955, Quantity: 100, UpdateTime: entryMs},
	}
	verdicts := map[string]reviewVerdict{
		"BNBUSDT":  {Action: "tighten", Confidence: 75, Reasoning: "crowded short"},
		"XRPUSDT":  {Action: "exit", Confidence: 85, Reasoning: "major bullish catalyst"},
		"LINKUSDT": {Action: "exit", Confidence: 70, Reasoning: "unverified rumor"},
		"LTCUSDT":  {Action: "hold", Confidence: 70, Reasoning: "clean"},
		"UNIUSDT":  {Action: "mystery", Confidence: 60, Reasoning: "unrecognized"},
		"JOEUSDT":  {Action: "caution", Confidence: 90, Reasoning: "funding 100th pct, L/S 1.60 -> 1.85"},
		"ETHUSDT":  {Action: "reject", Confidence: 95, Reasoning: "do not add to long"},
		"SOLUSDT":  {Action: "caution", Confidence: 85, Reasoning: "short squeeze risk"},
		"AVAXUSDT": {Action: "reject", Confidence: 90, Reasoning: "avoid shorting"},
		"ADAUSDT":  {Action: "approve", Confidence: 75, Reasoning: "looks fine"},
		"DOTUSDT":  {Action: "reduce", Confidence: 80, Reasoning: "unknown action"},
	}

	cfg := store.DailyTrendConfig{ATRDays: 3, ATRMultiple: 3.0, ShortATRMultiple: 2.5, BreakevenR: -1}
	var logs []string
	logf := func(f string, args ...interface{}) { logs = append(logs, fmt.Sprintf(f, args...)) }
	rec := &store.DecisionRecord{}
	barFn := func(sym string) ([]market.Kline, error) {
		if sym == "SOLUSDT" || sym == "AVAXUSDT" {
			return shortBars, nil
		}
		return joeBars, nil
	}

	kept, weights := at.applyWeightedReviewVerdicts(cands, positions, verdicts, barFn, cfg, logf, rec)

	// Candidates: XRPUSDT vetoed (0.0x), BNBUSDT/LINKUSDT at 0.5x, LTCUSDT/UNIUSDT at 1.0x.
	if len(kept) != 4 {
		t.Fatalf("kept = %+v, want 4 candidates (only XRPUSDT dropped)", kept)
	}
	if weights["BNBUSDT"] != 0.5 || weights["LINKUSDT"] != 0.5 || weights["LTCUSDT"] != 1.0 || weights["UNIUSDT"] != 1.0 {
		t.Fatalf("unexpected candidate weights: %+v", weights)
	}
	if _, droppedFound := weights["XRPUSDT"]; droppedFound {
		t.Fatalf("vetoed XRPUSDT should not have a weight entry: %+v", weights)
	}

	// Open positions: caution & reject MUST tighten stops (never market-close!).
	if len(mock.closeLongCalls) != 0 || len(mock.closeShortCalls) != 0 {
		t.Fatalf("caution/reject on open positions must NEVER market close: closeLong=%+v closeShort=%+v",
			mock.closeLongCalls, mock.closeShortCalls)
	}
	if len(mock.setStopCalls) != 4 {
		t.Fatalf("expected 4 tightened stops (JOE, ETH, SOL, AVAX), got %+v", mock.setStopCalls)
	}
	stopsBySym := map[string]fakeStopCall{}
	for _, sc := range mock.setStopCalls {
		stopsBySym[sc.symbol] = sc
	}
	for _, sym := range []string{"JOEUSDT", "ETHUSDT"} {
		sc, ok := stopsBySym[sym]
		if !ok || sc.positionSide != "LONG" || math.Abs(sc.stopPrice-wantJoeStop) > 1e-6 {
			t.Fatalf("%s tightened LONG stop = %+v, want %.5f", sym, sc, wantJoeStop)
		}
	}
	for _, sym := range []string{"SOLUSDT", "AVAXUSDT"} {
		sc, ok := stopsBySym[sym]
		if !ok || sc.positionSide != "SHORT" || math.Abs(sc.stopPrice-wantShortStop) > 1e-6 {
			t.Fatalf("%s tightened SHORT stop = %+v, want %.5f", sym, sc, wantShortStop)
		}
	}
	if _, ok := stopsBySym["ADAUSDT"]; ok {
		t.Fatalf("approve on open position must not tighten stop: %+v", stopsBySym["ADAUSDT"])
	}
	if _, ok := stopsBySym["DOTUSDT"]; ok {
		t.Fatalf("unknown verdict on open position must not tighten stop: %+v", stopsBySym["DOTUSDT"])
	}

	joinedLogs := strings.Join(logs, "\n")
	for _, want := range []string{
		`BNBUSDT short: WARNING AI weighted review mapped candidate verdict "tighten" -> "caution"`,
		`XRPUSDT short: WARNING AI weighted review mapped candidate verdict "exit" -> "reject"`,
		`LINKUSDT short: WARNING AI weighted review mapped candidate verdict "exit" -> "reject"`,
		`LINKUSDT short: AI exit (70% < 80%) downgraded to 0.50x caution weight`,
		`LTCUSDT long: WARNING AI weighted review mapped candidate verdict "hold" -> "approve"`,
		`UNIUSDT long: WARNING AI weighted review unrecognized candidate verdict "mystery"`,
		`JOEUSDT long: WARNING AI weighted review mapped position verdict "caution" -> "tighten"`,
		`ETHUSDT long: WARNING AI weighted review mapped position verdict "reject" -> "tighten"`,
		`SOLUSDT short: WARNING AI weighted review mapped position verdict "caution" -> "tighten"`,
		`AVAXUSDT short: WARNING AI weighted review mapped position verdict "reject" -> "tighten"`,
		`ADAUSDT long: WARNING AI weighted review mapped position verdict "approve" -> "hold"`,
		`DOTUSDT long: WARNING AI weighted review unrecognized position verdict "reduce"`,
	} {
		if !strings.Contains(joinedLogs, want) {
			t.Errorf("weighted review logs missing %q\n---\n%s", want, joinedLogs)
		}
	}
}
