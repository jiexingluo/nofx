package trader

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
	"nofx/trader/types"
)

func TestParseReviewVerdicts(t *testing.T) {
	raw := "<reasoning>**Checking news**</reasoning>\n" +
		`[{"symbol":"xmrusdt","action":"Approve","confidence":72,"reasoning":"No event risk.","leverage":null,"position_size_usd":null,"stop_loss":null,"take_profit":null,"price":null,"quantity":null,"risk_usd":null},` +
		`{"symbol":"UNIUSDT","action":"reject","confidence":64.6,"reasoning":"Exploit reported."},` +
		`{"symbol":"ZECUSDT","action":"maybe","confidence":50,"reasoning":"?"}]`
	got, reasoning, err := parseReviewVerdicts(raw)
	if err != nil {
		t.Fatal(err)
	}
	if reasoning != "**Checking news**" {
		t.Fatalf("reasoning = %q", reasoning)
	}
	if v := got["XMRUSDT"]; v.Action != "approve" || v.Confidence != 72 {
		t.Fatalf("XMR verdict = %+v (symbol and action should be normalised)", v)
	}
	if v := got["UNIUSDT"]; v.Action != "reject" || v.Confidence != 65 || v.Reasoning != "Exploit reported." {
		t.Fatalf("UNI verdict = %+v", v)
	}
	if _, ok := got["ZECUSDT"]; ok {
		t.Fatal("an unknown action must be dropped")
	}

	if _, _, err := parseReviewVerdicts("I cannot help with that."); err == nil {
		t.Fatal("a response without a JSON array must be an error")
	}
	if _, _, err := parseReviewVerdicts(`[{"symbol":"X","action":"buy"}]`); err == nil {
		t.Fatal("a response with no usable verdict must be an error")
	}
}

func TestDailyReviewMode(t *testing.T) {
	for in, want := range map[string]string{
		"":           reviewOff,
		"off":        reviewOff,
		" Shadow ":   reviewShadow,
		"WEIGHTED":   reviewWeighted,
		"enforce":    reviewEnforce,
		"yes":        reviewOff,
	} {
		if got := dailyReviewMode(store.DailyTrendConfig{AIReview: in}); got != want {
			t.Errorf("dailyReviewMode(%q) = %q, want %q", in, got, want)
		}
	}
}

func risingBars(n int, start float64) []market.Kline {
	bars := make([]market.Kline, n)
	for i := range bars {
		c := start * (1 + 0.01*float64(i))
		bars[i] = market.Kline{High: c * 1.02, Low: c * 0.98, Close: c, CloseTime: int64(i+1) * 86_400_000}
	}
	return bars
}

func TestBuildReviewDossier(t *testing.T) {
	now := time.Date(2026, 11, 7, 0, 30, 0, 0, time.UTC)
	cand := dailyCandidate{symbol: "XMRUSDT", reason: "daily close 400 > 20-day high 390 (+2.56%) and above EMA50"}
	pos := kernel.PositionInfo{Symbol: "ZECUSDT", Side: "long", EntryPrice: 100, MarkPrice: 110, UpdateTime: now.Add(-48 * time.Hour).UnixMilli()}
	funding := make([]market.FundingPoint, 10)
	for i := range funding {
		funding[i] = market.FundingPoint{Time: int64(i) * 28_800_000, Rate: 0.0001 * float64(i+1)}
	}
	c := reviewContext{
		now:       now,
		btc:       risingBars(60, 70000),
		valuation: &market.ValuationData{TotalMarketCap: 2.6e12, MarketCapChange24h: -1.2, BTCDominance: 59.3},
		fearGreed: []market.FearGreedPoint{{Value: 30, Label: "Fear"}, {Value: 28, Label: "Fear"}},
		news: []market.NewsItem{
			{Title: "Monero exchange delisting rumours denied", Source: "decrypt.co", Published: now.Add(-5 * time.Hour)},
			{Title: "Bitcoin steadies after selloff", Source: "cointelegraph.com", Published: now.Add(-2 * time.Hour)},
		},
		coins: []coinContext{
			{symbol: "XMRUSDT", candidate: &cand, bars: risingBars(60, 300), funding: funding,
				oi: []market.OpenInterestPoint{{Value: 100e6}, {Value: 110e6}}, longShort: []market.LongShortPoint{{Ratio: 1.8}}},
			{symbol: "ZECUSDT", position: &pos}, // every data source failed
		},
	}
	got := buildReviewDossier(c)
	for _, want := range []string{
		"## Market", "BTC daily close", "Latest crypto headlines (72h):", "Total crypto market cap $2600B (24h -1.2%)", "Fear & Greed: 28 (Fear)",
		"2h ago, cointelegraph.com: Bitcoin steadies after selloff",
		"## Candidate XMRUSDT — daily close 400", "Allowed actions: boost | approve | caution | reject",
		"Funding: last 0.1000%, 3-print mean 0.0900% = 90th percentile",
		"Open interest: $110.0M, 1d +10.0%", "Long/short account ratio: 1.80",
		"Headlines mentioning XMR (72h):\n- 5h ago, decrypt.co: Monero exchange delisting rumours denied",
		"## Open position ZECUSDT — entry 100, mark 110 (+10.00%), held 2.0 days", "Allowed actions: hold | tighten | exit",
		"Funding: unavailable", "Open interest: unavailable", "Headlines mentioning ZEC (72h):\n- none found",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("dossier missing %q\n---\n%s", want, got)
		}
	}
}

func TestApplyReviewVerdictsDropsRejectedCandidates(t *testing.T) {
	at := &AutoTrader{}
	cands := []dailyCandidate{{symbol: "AUSDT"}, {symbol: "BUSDT"}, {symbol: "CUSDT"}}
	verdicts := map[string]reviewVerdict{"BUSDT": {Action: "reject", Reasoning: "hack"}, "AUSDT": {Action: "approve"}}
	var logs []string
	logf := func(f string, a ...interface{}) { logs = append(logs, f) }
	kept := at.applyReviewVerdicts(cands, nil, verdicts, nil, store.DailyTrendConfig{}, logf, &store.DecisionRecord{})
	if len(kept) != 2 || kept[0].symbol != "AUSDT" || kept[1].symbol != "CUSDT" {
		t.Fatalf("kept = %+v, want A and C (no verdict means kept)", kept)
	}
}

func TestParseReviewVerdictsWeightedActions(t *testing.T) {
	raw := `[{"symbol":"VVVUSDT","action":"boost","confidence":78,"reasoning":"Major catalyst"},` +
		`{"symbol":"PEPEUSDT","action":"caution","confidence":70,"reasoning":"Crowded funding"},` +
		`{"symbol":"SOLUSDT","action":"neutral","confidence":65,"reasoning":"Clean breakout"},` +
		`{"symbol":"ZECUSDT","action":"tighten","confidence":80,"reasoning":"Privacy controversy"}]`
	got, _, err := parseReviewVerdicts(raw)
	if err != nil {
		t.Fatal(err)
	}
	if got["VVVUSDT"].Action != "boost" || got["VVVUSDT"].Weight != 1.25 {
		t.Fatalf("VVV verdict = %+v", got["VVVUSDT"])
	}
	if got["PEPEUSDT"].Action != "caution" || got["PEPEUSDT"].Weight != 0.5 {
		t.Fatalf("PEPE verdict = %+v", got["PEPEUSDT"])
	}
	if got["SOLUSDT"].Action != "approve" || got["SOLUSDT"].Weight != 1.0 {
		t.Fatalf("SOL neutral should map to approve/1.0: %+v", got["SOLUSDT"])
	}
	if got["ZECUSDT"].Action != "tighten" {
		t.Fatalf("ZEC verdict = %+v", got["ZECUSDT"])
	}
}

func TestWeightedOutcomesRespectConfidenceFloors(t *testing.T) {
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "reject", Confidence: 85}); !drop || w != 0 || down || note != "" {
		t.Fatalf("reject 85%% should veto: got (w=%v drop=%v down=%v note=%q)", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "reject", Confidence: 70}); drop || w != 0.5 || !down || note != "" {
		t.Fatalf("reject 70%% should downgrade to 0.5x caution: got (w=%v drop=%v down=%v note=%q)", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "boost", Confidence: 75}); drop || w != 1.25 || down || note != "" {
		t.Fatalf("boost should weight 1.25x: got (w=%v drop=%v down=%v note=%q)", w, drop, down, note)
	}
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "exit", Confidence: 90}); !closeNow || tighten || down || note != "" {
		t.Fatalf("exit 90%% should close: got (%v,%v,%v,%q)", closeNow, tighten, down, note)
	}
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "exit", Confidence: 78}); closeNow || !tighten || !down || note != "" {
		t.Fatalf("exit 78%% should downgrade to tighten: got (%v,%v,%v,%q)", closeNow, tighten, down, note)
	}
}

func TestApplyWeightedReviewVerdictsCandidateWeights(t *testing.T) {
	at := &AutoTrader{}
	cands := []dailyCandidate{{symbol: "BOOSTUSDT"}, {symbol: "CAUTUSDT"}, {symbol: "VETOUSDT"}, {symbol: "LOWREJUSDT"}, {symbol: "PLAINUSDT"}}
	verdicts := map[string]reviewVerdict{
		"BOOSTUSDT":  {Action: "boost", Confidence: 80, Reasoning: "listing"},
		"CAUTUSDT":   {Action: "caution", Confidence: 70, Reasoning: "crowded"},
		"VETOUSDT":   {Action: "reject", Confidence: 85, Reasoning: "exploit"},
		"LOWREJUSDT": {Action: "reject", Confidence: 65, Reasoning: "uncertain"},
	}
	kept, weights := at.applyWeightedReviewVerdicts(cands, nil, verdicts, nil, store.DailyTrendConfig{ATRMultiple: 3}, func(string, ...interface{}) {}, &store.DecisionRecord{})
	if len(kept) != 4 {
		t.Fatalf("kept %d candidates (%+v), want 4 (only VETOUSDT dropped)", len(kept), kept)
	}
	if weights["BOOSTUSDT"] != 1.25 || weights["CAUTUSDT"] != 0.5 || weights["LOWREJUSDT"] != 0.5 {
		t.Fatalf("unexpected weights: %+v", weights)
	}
}

func TestMergeCoinHeadlinesDeduplicates(t *testing.T) {
	t1 := time.Date(2026, 11, 26, 7, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 26, 6, 0, 0, 0, time.UTC)
	global := []market.NewsItem{{Title: "Venice AI faces privacy allegations", Source: "cryptobriefing.com", Published: t2}}
	coin := []market.NewsItem{
		{Title: "Venice AI faces privacy allegations", Source: "news.google.com", Published: t2},
		{Title: "Venice AI Founder Defends Privacy After VVV Slide", Source: "news.google.com", Published: t1},
	}
	got := mergeCoinHeadlines(global, coin, "VVVUSDT")
	if len(got) != 2 || got[0].Title != "Venice AI Founder Defends Privacy After VVV Slide" {
		t.Fatalf("got %+v, want 2 deduplicated newest-first items", got)
	}
}

func TestBuildReviewDossierShortCandidateAndOpenShortPnLSign(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 5, 0, 0, time.UTC)
	shortCand := dailyCandidate{symbol: "SOLUSDT", side: "short", reason: "short breakdown: close 54.0 < 20-day low 55.0 (-1.82%) and below EMA50"}
	winShort := kernel.PositionInfo{Symbol: "AVAXUSDT", Side: "short", EntryPrice: 10, MarkPrice: 8.5, UpdateTime: now.Add(-72 * time.Hour).UnixMilli()}
	loseShort := kernel.PositionInfo{Symbol: "ETHUSDT", Side: "short", EntryPrice: 1500, MarkPrice: 1650, UpdateTime: now.Add(-24 * time.Hour).UnixMilli()}

	// 250-bar BTC series triggers EMA50 vs EMA200 line in dossier.
	c := reviewContext{
		now: now,
		btc: risingBars(250, 40000),
		coins: []coinContext{
			{symbol: "SOLUSDT", candidate: &shortCand, bars: risingBars(60, 60)},
			{symbol: "AVAXUSDT", position: &winShort},
			{symbol: "ETHUSDT", position: &loseShort},
		},
	}
	got := buildReviewDossier(c)
	for _, want := range []string{
		"EMA50", "vs EMA200",
		"## Candidate SOLUSDT (SHORT) — short breakdown: close 54.0",
		"Direction: SHORT",
		// Winning short: entry 10, mark 8.5 -> (1 - 8.5/10)*100 = +15.00%
		"## Open position AVAXUSDT (SHORT) — entry 10, mark 8.5 (+15.00%), held 3.0 days",
		// Losing short: entry 1500, mark 1650 -> (1 - 1650/1500)*100 = -10.00%
		"## Open position ETHUSDT (SHORT) — entry 1500, mark 1650 (-10.00%), held 1.0 days",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("short dossier missing %q\n---\n%s", want, got)
		}
	}
}

func TestApplyWeightedReviewVerdictsForShortPositions(t *testing.T) {
	now := time.Date(2026, 12, 19, 0, 5, 0, 0, time.UTC)
	entryMs := now.Add(-5 * 24 * time.Hour).UnixMilli()
	// Constant range ±2 -> Wilder ATR = 4. Lowest close after entry is 80.
	// Tightened 2.0xATR short stop = 80 + 2.0*4 = 88.
	bars := []market.Kline{
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 4000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 3000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 2000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 1000},
		{High: 82, Low: 78, Close: 80, CloseTime: entryMs + 1000},
	}
	atr := wilderATR(bars, 3)
	wantTightStop := 80 + 2.0*atr

	mock := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"SOLUSDT":  {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantTightStop + 6.0}},
			"AVAXUSDT": {{Symbol: "AVAXUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantTightStop + 6.0}},
		},
	}
	at := &AutoTrader{trader: mock}
	cands := []dailyCandidate{
		{symbol: "ETHUSDT", side: "short"},
		{symbol: "DOGEUSDT", side: "short"},
	}
	positions := []kernel.PositionInfo{
		{Symbol: "SOLUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "AVAXUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "LINKUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
	}
	verdicts := map[string]reviewVerdict{
		"ETHUSDT":  {Action: "boost", Confidence: 80, Reasoning: "major unlock"},
		"DOGEUSDT": {Action: "reject", Confidence: 85, Reasoning: "surprise ETF listing"},
		"SOLUSDT":  {Action: "tighten", Confidence: 75, Reasoning: "short squeeze risk"},
		"AVAXUSDT": {Action: "exit", Confidence: 70, Reasoning: "mild bounce rumor"}, // < 85% -> downgrade to tighten
		"LINKUSDT": {Action: "exit", Confidence: 90, Reasoning: "major ETF shock"},   // >= 85% -> immediate CloseShort
	}
	cfg := store.DailyTrendConfig{ATRDays: 3, ATRMultiple: 3.0, ShortATRMultiple: 2.5}
	rec := &store.DecisionRecord{}
	kept, weights := at.applyWeightedReviewVerdicts(cands, positions, verdicts,
		func(string) ([]market.Kline, error) { return bars, nil }, cfg, func(string, ...interface{}) {}, rec)

	if len(kept) != 1 || kept[0].symbol != "ETHUSDT" || weights["ETHUSDT"] != 1.25 {
		t.Fatalf("short candidates = %+v weights=%+v, want only ETHUSDT @ 1.25x", kept, weights)
	}
	if len(mock.setStopCalls) != 2 {
		t.Fatalf("expected 2 tightened SHORT stops (SOLUSDT tighten + AVAXUSDT downgraded exit), got %+v", mock.setStopCalls)
	}
	for _, sc := range mock.setStopCalls {
		if sc.positionSide != "SHORT" || math.Abs(sc.stopPrice-wantTightStop) > 1e-9 {
			t.Fatalf("unexpected tightened short stop: %+v, want SHORT @ %.6f", sc, wantTightStop)
		}
	}
	if len(mock.closeShortCalls) != 1 || mock.closeShortCalls[0].symbol != "LINKUSDT" {
		t.Fatalf("expected LINKUSDT high-confidence exit via CloseShort, got %+v", mock.closeShortCalls)
	}
	if len(rec.Decisions) != 1 || rec.Decisions[0].Action != "close_short" || rec.Decisions[0].Symbol != "LINKUSDT" {
		t.Fatalf("unexpected close decision: %+v", rec.Decisions)
	}
}

func TestApplyReviewVerdictsEnforceClosesShort(t *testing.T) {
	mock := &fakeDailyTrendTrader{}
	at := &AutoTrader{trader: mock}
	positions := []kernel.PositionInfo{{Symbol: "SOLUSDT", Side: "short", EntryPrice: 60, MarkPrice: 62, Quantity: 1}}
	verdicts := map[string]reviewVerdict{"SOLUSDT": {Action: "exit", Confidence: 90, Reasoning: "major catalyst"}}
	rec := &store.DecisionRecord{}
	at.applyReviewVerdicts(nil, positions, verdicts, nil, store.DailyTrendConfig{}, func(string, ...interface{}) {}, rec)
	if len(mock.closeShortCalls) != 1 || mock.closeShortCalls[0].symbol != "SOLUSDT" {
		t.Fatalf("enforce mode exit must close short via CloseShort, got %+v", mock.closeShortCalls)
	}
}

func TestDailyReviewSystemPromptSeparatesCandidateAndPositionEnums(t *testing.T) {
	for _, want := range []string{
		"STRICT ACTION ENUM RULES",
		`MUST ONLY use one of: "boost", "approve", "caution", "reject"`,
		`NEVER output "hold", "tighten", or "exit" for a candidate`,
		`MUST ONLY use one of: "hold", "tighten", "exit"`,
		`NEVER output "boost", "approve", "caution", or "reject" for an open position`,
		`use "tighten" — NEVER "caution" or "reject"`,
		`"action": "approve"`,
		`"action": "tighten"`,
	} {
		if !strings.Contains(dailyReviewSystemPrompt, want) {
			t.Errorf("dailyReviewSystemPrompt missing %q", want)
		}
	}
	// Verify the embedded JSON example parses cleanly and demonstrates both enums.
	parsed, _, err := parseReviewVerdicts(dailyReviewSystemPrompt)
	if err != nil {
		t.Fatalf("prompt JSON example failed to parse: %v", err)
	}
	if parsed["XMRUSDT"].Action != "approve" || parsed["JOEUSDT"].Action != "tighten" {
		t.Fatalf("prompt JSON example should demonstrate candidate approve and open-position tighten, got %+v", parsed)
	}
}

func TestWeightedOutcomeDefensiveCrossEnumMapping(t *testing.T) {
	// Open position cross-emissions: caution and reject MUST map to tighten (never silent hold, never market exit).
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "caution", Confidence: 90}); closeNow || !tighten || down || !strings.Contains(note, `mapped position verdict "caution" -> "tighten"`) {
		t.Fatalf("position caution -> got (%v,%v,%v,%q), want tighten with warning note", closeNow, tighten, down, note)
	}
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "reject", Confidence: 95}); closeNow || !tighten || down || !strings.Contains(note, `mapped position verdict "reject" -> "tighten"`) {
		t.Fatalf("position reject -> got (%v,%v,%v,%q), want tighten (NOT closeNow) with warning note", closeNow, tighten, down, note)
	}
	for _, action := range []string{"boost", "approve"} {
		if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: action, Confidence: 70}); closeNow || tighten || down || !strings.Contains(note, `mapped position verdict`) {
			t.Fatalf("position %q -> got (%v,%v,%v,%q), want hold with warning note", action, closeNow, tighten, down, note)
		}
	}
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "reduce", Confidence: 80}); closeNow || tighten || down || !strings.Contains(note, `unrecognized position verdict "reduce"`) {
		t.Fatalf("position unknown -> got (%v,%v,%v,%q), want hold with unrecognized warning", closeNow, tighten, down, note)
	}
	if closeNow, tighten, down, note := weightedPositionOutcome(reviewVerdict{Action: "hold", Confidence: 75}); closeNow || tighten || down || note != "" {
		t.Fatalf("position hold -> got (%v,%v,%v,%q), want silent hold", closeNow, tighten, down, note)
	}

	// Candidate cross-emissions: tighten -> caution (0.5x), exit -> reject (>=80% veto / <80% 0.5x), hold/unknown -> approve with warning.
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "tighten", Confidence: 75}); w != 0.5 || drop || down || !strings.Contains(note, `mapped candidate verdict "tighten" -> "caution"`) {
		t.Fatalf("candidate tighten -> got (%v,%v,%v,%q), want 0.5x with warning", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "exit", Confidence: 85}); w != 0 || !drop || down || !strings.Contains(note, `mapped candidate verdict "exit" -> "reject"`) {
		t.Fatalf("candidate exit 85%% -> got (%v,%v,%v,%q), want veto with warning", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "exit", Confidence: 70}); w != 0.5 || drop || !down || !strings.Contains(note, `mapped candidate verdict "exit" -> "reject"`) {
		t.Fatalf("candidate exit 70%% -> got (%v,%v,%v,%q), want downgraded 0.5x with warning", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "hold", Confidence: 70}); w != 1.0 || drop || down || !strings.Contains(note, `mapped candidate verdict "hold" -> "approve"`) {
		t.Fatalf("candidate hold -> got (%v,%v,%v,%q), want 1.0x with warning", w, drop, down, note)
	}
	if w, drop, down, note := weightedCandidateOutcome(reviewVerdict{Action: "unknown_verb", Confidence: 60}); w != 1.0 || drop || down || !strings.Contains(note, `unrecognized candidate verdict "unknown_verb"`) {
		t.Fatalf("candidate unknown -> got (%v,%v,%v,%q), want 1.0x with unrecognized warning", w, drop, down, note)
	}
}

func TestApplyReviewVerdictsEnforceDefensiveCrossEnumMapping(t *testing.T) {
	now := time.Date(2026, 12, 24, 0, 1, 0, 0, time.UTC)
	entryMs := now.Add(-5 * 24 * time.Hour).UnixMilli()
	longBars := []market.Kline{
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 4000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 3000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 2000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 1000},
		{High: 112, Low: 108, Close: 110, CloseTime: entryMs + 1000},
	}
	shortBars := []market.Kline{
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 4000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 3000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 2000},
		{High: 102, Low: 98, Close: 100, CloseTime: entryMs - 1000},
		{High: 82, Low: 78, Close: 80, CloseTime: entryMs + 1000},
	}
	wantLongStop := 110 - 2.0*wilderATR(longBars, 3)
	wantShortStop := 80 + 2.0*wilderATR(shortBars, 3)

	mock := &fakeDailyTrendTrader{
		openOrders: map[string][]types.OpenOrder{
			"JOEUSDT":  {{Symbol: "JOEUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: wantLongStop - 6.0}},
			"ETHUSDT":  {{Symbol: "ETHUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: wantLongStop - 6.0}},
			"SOLUSDT":  {{Symbol: "SOLUSDT", PositionSide: "SHORT", Type: "STOP_MARKET", StopPrice: wantShortStop + 6.0}},
			"ADAUSDT":  {{Symbol: "ADAUSDT", PositionSide: "LONG", Type: "STOP_MARKET", StopPrice: wantLongStop - 6.0}},
		},
	}
	at := &AutoTrader{trader: mock}
	cands := []dailyCandidate{
		{symbol: "EXITCAND", side: "long"},
		{symbol: "TIGHTCAND", side: "long"},
		{symbol: "UNKCAND", side: "short"},
	}
	positions := []kernel.PositionInfo{
		{Symbol: "JOEUSDT", Side: "long", EntryPrice: 100, MarkPrice: 108, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "ETHUSDT", Side: "long", EntryPrice: 100, MarkPrice: 108, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "SOLUSDT", Side: "short", EntryPrice: 100, MarkPrice: 82, Quantity: 1, UpdateTime: entryMs},
		{Symbol: "ADAUSDT", Side: "long", EntryPrice: 100, MarkPrice: 108, Quantity: 1, UpdateTime: entryMs},
	}
	verdicts := map[string]reviewVerdict{
		"EXITCAND":  {Action: "exit", Confidence: 85, Reasoning: "hack"},
		"TIGHTCAND": {Action: "tighten", Confidence: 70, Reasoning: "crowded"},
		"UNKCAND":   {Action: "bogus", Confidence: 50, Reasoning: "unclear"},
		"JOEUSDT":   {Action: "caution", Confidence: 90, Reasoning: "crowded long"},
		"ETHUSDT":   {Action: "reject", Confidence: 90, Reasoning: "do not add"},
		"SOLUSDT":   {Action: "caution", Confidence: 85, Reasoning: "squeeze risk"},
		"ADAUSDT":   {Action: "weird", Confidence: 60, Reasoning: "unknown"},
	}
	cfg := store.DailyTrendConfig{ATRDays: 3, ATRMultiple: 3.0, ShortATRMultiple: 2.5, BreakevenR: -1}
	var logs []string
	logf := func(f string, args ...interface{}) { logs = append(logs, fmt.Sprintf(f, args...)) }
	kept := at.applyReviewVerdicts(cands, positions, verdicts, func(sym string) ([]market.Kline, error) {
		if sym == "SOLUSDT" {
			return shortBars, nil
		}
		return longBars, nil
	}, cfg, logf, &store.DecisionRecord{})

	if len(kept) != 2 || kept[0].symbol != "TIGHTCAND" || kept[1].symbol != "UNKCAND" {
		t.Fatalf("enforce kept = %+v, want EXITCAND dropped and TIGHTCAND/UNKCAND kept", kept)
	}
	if len(mock.closeLongCalls) != 0 || len(mock.closeShortCalls) != 0 {
		t.Fatalf("caution/reject on open positions must NEVER market-close: closeLong=%+v closeShort=%+v", mock.closeLongCalls, mock.closeShortCalls)
	}
	if len(mock.setStopCalls) != 3 {
		t.Fatalf("expected 3 tightened stops (JOEUSDT, ETHUSDT, SOLUSDT), got %+v", mock.setStopCalls)
	}
	joinedLogs := strings.Join(logs, "\n")
	for _, want := range []string{
		`EXITCAND long: WARNING AI enforce review mapped candidate verdict "exit" -> "reject"`,
		`TIGHTCAND long: WARNING AI enforce review mapped candidate verdict "tighten" -> "caution"`,
		`UNKCAND short: WARNING AI enforce review unrecognized candidate verdict "bogus"`,
		`JOEUSDT long: WARNING AI enforce review mapped position verdict "caution" -> "tighten"`,
		`ETHUSDT long: WARNING AI enforce review mapped position verdict "reject" -> "tighten"`,
		`SOLUSDT short: WARNING AI enforce review mapped position verdict "caution" -> "tighten"`,
		`ADAUSDT long: WARNING AI enforce review unrecognized position verdict "weird"`,
	} {
		if !strings.Contains(joinedLogs, want) {
			t.Errorf("enforce logs missing %q\n---\n%s", want, joinedLogs)
		}
	}
}
