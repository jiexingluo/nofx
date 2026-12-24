package trader

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
)

// AI review for the daily trend mode (risk_control.daily_trend.ai_review).
//
// The rules decide what to trade; the AI is asked only what the rules cannot
// see — event risk in the news, a breakout the news contradicts, market-wide
// stress — with market, sentiment, positioning and news context in front of
// it. In "shadow" mode its verdicts are recorded but change nothing, so its
// value can be measured (approved vs rejected outcomes) before it is trusted.
//
// What the AI is told about sentiment and positioning follows the 2026-11
// backtest of this scheme: mechanical filters hurt — skipping entries with
// funding in its top 10% would have cut 6 of the 10 biggest winners — so
// those numbers are context, never a rule.

const (
	reviewOff      = "off"
	reviewShadow   = "shadow"
	reviewWeighted = "weighted"
	reviewEnforce  = "enforce"

	weightedRejectMinConfidence  = 80
	weightedExitMinConfidence    = 85
	weightedTightStopATRMultiple = 2.0
)

const dailyReviewSystemPrompt = `You are the sentiment and event-risk reviewer for a rule-based crypto trend-following system (Binance USDT-M perpetuals, three-regime long/short engine).

How the system trades:
- BULL REGIME (BTC close > EMA50): buys coins whose daily close beats the highest close of the prior 20 days and sits above EMA50. The stop sits below entry and trails the highest daily close; no profit target; max hold 60 days.
- SHALLOW PULLBACK (BTC <= EMA50, EMA50 >= EMA200): pauses new entries.
- STRUCTURAL DEATH CROSS BEAR REGIME (BTC < EMA50 and EMA50 < EMA200): shorts liquid top-10 majors on downtrend pullback/breakdown signals. The stop sits above entry and trails the lowest daily close downward; any open short is closed immediately if BTC closes back above EMA50.
Macro regime gating, extreme-greed/extreme-fear brakes, and deeply-negative funding filters are ALREADY enforced by code. Expect a win rate near 35-45%: most trades lose a little and the profit comes from a few large trends. Never reject a LONG breakout for being "already up" or "overbought", and never reject a SHORT signal solely for being "already down" or "oversold".

Your verdict directly sets the sentiment/news weight on each signal. Check BOTH the section type ("## Candidate ..." vs "## Open position ...") AND the Direction (LONG or SHORT) of every item carefully!

STRICT ACTION ENUM RULES (NEVER MIX THE TWO SETS):
- Items titled "## Candidate ..." MUST ONLY use one of: "boost", "approve", "caution", "reject". NEVER output "hold", "tighten", or "exit" for a candidate.
- Items titled "## Open position ..." MUST ONLY use one of: "hold", "tighten", "exit". NEVER output "boost", "approve", "caution", or "reject" for an open position (to reduce risk on a crowded open position, use "tighten" — NEVER "caution" or "reject").

CANDIDATE verdicts (ONLY for "## Candidate ..." items — choose one of four):
- "boost" (1.25x size):
  - LONG: ONLY when there is a concrete positive coin-specific catalyst (major exchange listing, protocol milestone, verified adoption/partnership) AND long positioning is not severely overcrowded.
  - SHORT: ONLY when there is a concrete bearish coin-specific catalyst (hack/exploit, delisting, major imminent token unlock, insider/foundation distribution, severe regulatory/legal action) AND short positioning is not severely overcrowded.
- "approve" (1.0x standard size): default when the signal is clean and there is no material contradictory news.
- "caution" (0.5x half size):
  - LONG: crowded long positioning (high funding percentile + extreme long/short ratio + OI spike) or mixed/ambiguous negative news.
  - SHORT: crowded short positioning (low/negative funding percentile + heavily short-skewed positioning + short-squeeze risk) or mixed/ambiguous positive headlines.
- "reject" (0.0x veto, requires confidence >= 80):
  - LONG: ONLY for concrete, severe adverse coin-specific event risk (hacks/exploits, protocol failures/halts, delistings, major regulatory/legal action, large imminent unlocks, insider selling, depegs) OR an ACUTE 24h systemic crash (exchange insolvency/halt, stablecoin depeg, sudden >8-10% single-day BTC crash).
  - SHORT: ONLY for a concrete major bullish coin-specific shock catalyst (surprise major listing/ETF approval, landmark partnership/buyback, sudden protocol rescue) OR severe short-squeeze / deeply negative funding crowding where entering a short is dangerous.

OPEN POSITION verdicts (ONLY for "## Open position ..." items — choose one of three):
- "hold" (default): keep the standard trailing chandelier stop.
- "tighten": tighten the trailing stop to 2xATR to protect gains or reduce risk — for LONG on material negative coin-specific news or blow-off euphoria/crowded long positioning; for SHORT on emerging short-squeeze risk (negative funding crowding + OI spike + sharp bounce) or material bullish coin-specific news.
- "exit" (requires confidence >= 85): immediate market close ONLY for a NEW catastrophic contradictory event — for LONG: hack, exploit, delisting, protocol halt, or active exchange/stablecoin crisis; for SHORT: surprise ETF/major listing/buyback shock or active violent short-squeeze cascade where waiting for the trailing stop is unsafe.

CRITICAL: Do NOT reject or exit solely because BTC is in a multi-week trend or because Fear & Greed is elevated/depressed — macro regime and sentiment brakes are already enforced in code. Never invent news or numbers; if a section is missing, say so and judge on what is there.

Output only a JSON array, one object per symbol, using candidate actions ("boost"|"approve"|"caution"|"reject") ONLY for candidates and open-position actions ("hold"|"tighten"|"exit") ONLY for open positions, with exactly these fields:
[
  {"symbol": "XMRUSDT", "action": "approve", "confidence": 70, "reasoning": "Candidate example: clean breakout with no adverse news.", "leverage": null, "position_size_usd": null, "stop_loss": null, "take_profit": null, "price": null, "quantity": null, "risk_usd": null},
  {"symbol": "JOEUSDT", "action": "tighten", "confidence": 85, "reasoning": "Open position example: crowded funding and rising L/S ratio warrant tightening stop to 2xATR.", "leverage": null, "position_size_usd": null, "stop_loss": null, "take_profit": null, "price": null, "quantity": null, "risk_usd": null}
]`

// reviewVerdict is the AI's call on one symbol.
type reviewVerdict struct {
	Action     string  // candidates: boost | approve | caution | reject; positions: hold | tighten | exit
	Confidence int
	Weight     float64 // sizing weight in weighted mode: 0.0 / 0.5 / 1.0 / 1.25
	Reasoning  string
}

func dailyReviewMode(cfg store.DailyTrendConfig) string {
	switch strings.ToLower(strings.TrimSpace(cfg.AIReview)) {
	case reviewShadow:
		return reviewShadow
	case reviewWeighted:
		return reviewWeighted
	case reviewEnforce:
		return reviewEnforce
	}
	return reviewOff
}

// reviewDailyTrend asks the AI about this close's candidates and the open
// positions. A failed call or unparseable answer returns nil: the rules then
// trade unreviewed, exactly as with the review off.
func (at *AutoTrader) reviewDailyTrend(mode string, cands []dailyCandidate, positions []kernel.PositionInfo,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{}), record *store.DecisionRecord) map[string]reviewVerdict {
	if at.mcpClient == nil {
		logf("AI review (%s) skipped: no AI client", mode)
		return nil
	}
	dossier := buildReviewDossier(gatherReviewContext(cands, positions, bars, time.Now().UTC()))
	record.InputPrompt = dossier
	start := time.Now()
	raw, err := at.mcpClient.CallWithMessages(dailyReviewSystemPrompt, dossier)
	record.AIRequestDurationMs = time.Since(start).Milliseconds()
	record.RawResponse = raw
	if err != nil {
		logf("AI review (%s) failed, rules trade unreviewed: %v", mode, err)
		return nil
	}
	verdicts, reasoning, err := parseReviewVerdicts(raw)
	record.CoTTrace = reasoning
	if err != nil {
		logf("AI review (%s) unreadable, rules trade unreviewed: %v", mode, err)
		return nil
	}
	symbols := make([]string, 0, len(verdicts))
	for sym := range verdicts {
		symbols = append(symbols, sym)
	}
	sort.Strings(symbols)
	for _, sym := range symbols {
		v := verdicts[sym]
		logf("AI review (%s) %s → %s (%d%%): %s", mode, sym, v.Action, v.Confidence, v.Reasoning)
		record.Decisions = append(record.Decisions, store.DecisionAction{Action: "review_" + v.Action, Symbol: sym,
			Confidence: v.Confidence, Reasoning: v.Reasoning, Timestamp: time.Now().UTC(), Success: true})
	}
	for _, c := range cands {
		if _, ok := verdicts[c.symbol]; !ok {
			logf("AI review (%s) WARNING: no usable verdict returned for candidate %s", mode, c.symbol)
		}
	}
	for _, p := range positions {
		side := strings.ToLower(strings.TrimSpace(p.Side))
		if side != "long" && side != "short" {
			continue
		}
		if _, ok := verdicts[p.Symbol]; !ok {
			logf("AI review (%s) WARNING: no usable verdict returned for open position %s (%s)", mode, p.Symbol, side)
		}
	}
	return verdicts
}

// parseReviewVerdicts reads the AI's JSON array, tolerating a leading
// <reasoning> block and prose around the array. Unknown actions are dropped.
func parseReviewVerdicts(raw string) (map[string]reviewVerdict, string, error) {
	reasoning := ""
	if i := strings.Index(raw, "<reasoning>"); i >= 0 {
		if j := strings.Index(raw, "</reasoning>"); j > i {
			reasoning = strings.TrimSpace(raw[i+len("<reasoning>") : j])
			raw = raw[:i] + raw[j+len("</reasoning>"):]
		}
	}
	start, end := strings.Index(raw, "["), strings.LastIndex(raw, "]")
	if start < 0 || end <= start {
		return nil, reasoning, fmt.Errorf("no JSON array in the response")
	}
	var items []struct {
		Symbol     string   `json:"symbol"`
		Action     string   `json:"action"`
		Confidence *float64 `json:"confidence"`
		Reasoning  string   `json:"reasoning"`
	}
	if err := json.Unmarshal([]byte(raw[start:end+1]), &items); err != nil {
		return nil, reasoning, fmt.Errorf("bad JSON: %w", err)
	}
	out := make(map[string]reviewVerdict, len(items))
	for _, it := range items {
		action := strings.ToLower(strings.TrimSpace(it.Action))
		switch action {
		case "neutral":
			action = "approve"
		case "approve", "boost", "caution", "reject", "hold", "tighten", "exit":
		default:
			continue
		}
		v := reviewVerdict{
			Action:    action,
			Weight:    defaultVerdictWeight(action),
			Reasoning: strings.TrimSpace(it.Reasoning),
		}
		if it.Confidence != nil {
			v.Confidence = int(math.Round(*it.Confidence))
		}
		out[strings.ToUpper(strings.TrimSpace(it.Symbol))] = v
	}
	if len(out) == 0 {
		return nil, reasoning, fmt.Errorf("no usable verdicts")
	}
	return out, reasoning, nil
}

func defaultVerdictWeight(action string) float64 {
	switch action {
	case "reject":
		return 0.0
	case "caution":
		return 0.5
	case "boost":
		return 1.25
	default:
		return 1.0
	}
}

// normalizeCandidateVerdict maps an AI action emitted for a new entry candidate
// into the valid candidate enum (boost | approve | caution | reject). Cross-
// emitted open-position actions and unrecognized strings return a safe
// defensive mapping plus a non-empty warning so nothing fails silently.
func normalizeCandidateVerdict(rawAction string) (effective string, warning string) {
	action := strings.ToLower(strings.TrimSpace(rawAction))
	switch action {
	case "approve", "boost", "caution", "reject":
		return action, ""
	case "tighten":
		return "caution", `mapped candidate verdict "tighten" -> "caution"`
	case "exit":
		return "reject", `mapped candidate verdict "exit" -> "reject"`
	case "hold":
		return "approve", `mapped candidate verdict "hold" -> "approve"`
	default:
		return "approve", fmt.Sprintf("unrecognized candidate verdict %q -> treated as \"approve\"", rawAction)
	}
}

// normalizePositionVerdict maps an AI action emitted for an open position into
// the valid position enum (hold | tighten | exit). Misused entry-risk actions
// ("caution", "reject") defensively map to "tighten" (2.0xATR) instead of
// silently falling through to "hold", and any other non-position action returns
// an explicit warning.
func normalizePositionVerdict(rawAction string) (effective string, warning string) {
	action := strings.ToLower(strings.TrimSpace(rawAction))
	switch action {
	case "hold", "tighten", "exit":
		return action, ""
	case "caution":
		return "tighten", `mapped position verdict "caution" -> "tighten"`
	case "reject":
		return "tighten", `mapped position verdict "reject" -> "tighten"`
	case "boost", "approve":
		return "hold", fmt.Sprintf("mapped position verdict %q -> \"hold\"", action)
	default:
		return "hold", fmt.Sprintf("unrecognized position verdict %q -> treated as \"hold\"", rawAction)
	}
}

// weightedCandidateOutcome maps an AI verdict to its effective sizing weight
// in "weighted" mode. A reject (or cross-emitted exit) below
// weightedRejectMinConfidence is downgraded to 0.5x caution rather than vetoing
// a breakout outright. Non-empty mappedNote indicates a defensive enum mapping
// or unrecognized action that callers should log as a warning.
func weightedCandidateOutcome(v reviewVerdict) (weight float64, drop bool, downgraded bool, mappedNote string) {
	effective, note := normalizeCandidateVerdict(v.Action)
	switch effective {
	case "reject":
		if v.Confidence >= weightedRejectMinConfidence {
			return 0, true, false, note
		}
		return 0.5, false, true, note
	case "caution":
		return 0.5, false, false, note
	case "boost":
		return 1.25, false, false, note
	default:
		return 1.0, false, false, note
	}
}

// weightedPositionOutcome maps an AI verdict for an open position (long or
// short) in "weighted" mode: exit requires >= weightedExitMinConfidence,
// otherwise it downgrades to tightening the chandelier stop to 2xATR. Misused
// entry actions ("caution", "reject") defensively map to tighten with a
// non-empty mappedNote so risk-reduction verdicts are never silently dropped.
func weightedPositionOutcome(v reviewVerdict) (closeNow bool, tighten bool, downgraded bool, mappedNote string) {
	effective, note := normalizePositionVerdict(v.Action)
	switch effective {
	case "exit":
		if v.Confidence >= weightedExitMinConfidence {
			return true, false, false, note
		}
		return false, true, true, note
	case "tighten":
		return false, true, false, note
	default:
		return false, false, false, note
	}
}

// reviewContext is everything the dossier shows, gathered up front so the
// formatting is a pure function (and testable without the network).
type reviewContext struct {
	now        time.Time
	btc        []market.Kline
	valuation  *market.ValuationData
	fearGreed  []market.FearGreedPoint
	news       []market.NewsItem
	newsErrors []string
	coins      []coinContext
}

type coinContext struct {
	symbol    string
	candidate *dailyCandidate      // set for a breakout candidate
	position  *kernel.PositionInfo // set for an open position
	bars      []market.Kline
	funding   []market.FundingPoint
	oi        []market.OpenInterestPoint
	longShort []market.LongShortPoint
	coinNews  []market.NewsItem // coin-targeted news (e.g. Google News RSS)
	errs      []string
}

func gatherReviewContext(cands []dailyCandidate, positions []kernel.PositionInfo, bars func(string) ([]market.Kline, error), now time.Time) reviewContext {
	ctx := reviewContext{now: now}
	since := now.Add(-72 * time.Hour)
	ctx.btc, _ = bars("BTCUSDT")
	if v, err := market.FetchValuationData(); err == nil {
		ctx.valuation = v
	}
	if fg, err := market.FetchFearGreedHistory(31); err == nil {
		ctx.fearGreed = fg
	}
	news, errs := market.FetchRSSNews(market.DefaultNewsFeeds, since)
	for _, err := range errs {
		ctx.newsErrors = append(ctx.newsErrors, err.Error())
	}
	if ba, err := market.FetchBinanceAnnouncements(since); err == nil {
		news = append(news, ba...)
	} else {
		ctx.newsErrors = append(ctx.newsErrors, err.Error())
	}
	if token := os.Getenv("CRYPTOPANIC_API_TOKEN"); token != "" {
		if cp, err := market.FetchCryptoPanicNews(token, os.Getenv("CRYPTOPANIC_API_PLAN"), nil); err == nil {
			news = append(news, cp...)
		} else {
			ctx.newsErrors = append(ctx.newsErrors, err.Error())
		}
	}
	sort.SliceStable(news, func(i, j int) bool { return news[i].Published.After(news[j].Published) })
	ctx.news = news

	add := func(c coinContext) {
		c.bars, _ = bars(c.symbol)
		var err error
		if c.funding, err = market.FetchFundingHistory(c.symbol, 1000); err != nil {
			c.errs = append(c.errs, err.Error())
		}
		if c.oi, err = market.FetchOpenInterestHistory(c.symbol, "1d", 8); err != nil {
			c.errs = append(c.errs, err.Error())
		}
		if c.longShort, err = market.FetchLongShortAccountRatio(c.symbol, "1h", 25); err != nil {
			c.errs = append(c.errs, err.Error())
		}
		if gn, err := market.FetchCoinGoogleNews(c.symbol, since); err == nil {
			c.coinNews = gn
		} else {
			c.errs = append(c.errs, err.Error())
		}
		ctx.coins = append(ctx.coins, c)
	}
	for i := range cands {
		add(coinContext{symbol: cands[i].symbol, candidate: &cands[i]})
	}
	for i := range positions {
		side := strings.ToLower(strings.TrimSpace(positions[i].Side))
		if side == "long" || side == "short" {
			add(coinContext{symbol: positions[i].Symbol, position: &positions[i]})
		}
	}
	return ctx
}

// buildReviewDossier renders the context as the AI's user prompt.
func buildReviewDossier(c reviewContext) string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Review time: %s UTC\n\n## Market\n", c.now.Format("2006-01-02 15:04")))
	if line := trendLine("BTC", c.btc); line != "" {
		sb.WriteString(line + "\n")
	} else {
		sb.WriteString("BTC daily data: unavailable\n")
	}
	if v := c.valuation; v != nil {
		sb.WriteString(fmt.Sprintf("Total crypto market cap $%.0fB (24h %+.1f%%) | BTC dominance %.1f%%\n", v.TotalMarketCap/1e9, v.MarketCapChange24h, v.BTCDominance))
	}
	if n := len(c.fearGreed); n > 0 {
		last := c.fearGreed[n-1]
		line := fmt.Sprintf("Fear & Greed: %d (%s)", last.Value, last.Label)
		if n > 7 {
			line += fmt.Sprintf(", 7 days ago %d", c.fearGreed[n-8].Value)
		}
		if n > 30 {
			line += fmt.Sprintf(", 30 days ago %d", c.fearGreed[n-31].Value)
		}
		sb.WriteString(line + "\n")
	} else {
		sb.WriteString("Fear & Greed: unavailable\n")
	}
	sb.WriteString("\nLatest crypto headlines (72h):\n")
	var marketNews []market.NewsItem
	for _, n := range c.news {
		if market.IsCryptoHeadline(n) {
			marketNews = append(marketNews, n)
		}
	}
	writeHeadlines(&sb, marketNews, 10, c.now)
	if len(c.newsErrors) > 0 {
		sb.WriteString(fmt.Sprintf("(news sources that failed: %d)\n", len(c.newsErrors)))
	}

	for _, coin := range c.coins {
		sb.WriteString("\n")
		switch {
		case coin.candidate != nil:
			side := strings.ToLower(strings.TrimSpace(coin.candidate.side))
			if side == "short" {
				sb.WriteString(fmt.Sprintf("## Candidate %s (SHORT) — %s\n", coin.symbol, coin.candidate.reason))
				sb.WriteString("Direction: SHORT\n")
			} else {
				sb.WriteString(fmt.Sprintf("## Candidate %s — %s\n", coin.symbol, coin.candidate.reason))
				sb.WriteString("Direction: LONG\n")
			}
			sb.WriteString("Allowed actions: boost | approve | caution | reject\n")
		case coin.position != nil:
			p := coin.position
			side := strings.ToLower(strings.TrimSpace(p.Side))
			pnl := 0.0
			if p.EntryPrice > 0 {
				if side == "short" {
					pnl = (1 - p.MarkPrice/p.EntryPrice) * 100
				} else {
					pnl = (p.MarkPrice/p.EntryPrice - 1) * 100
				}
			}
			held := ""
			if p.UpdateTime > 0 {
				held = fmt.Sprintf(", held %.1f days", c.now.Sub(time.UnixMilli(p.UpdateTime)).Hours()/24)
			}
			if side == "short" {
				sb.WriteString(fmt.Sprintf("## Open position %s (SHORT) — entry %.6g, mark %.6g (%+.2f%%)%s\n", coin.symbol, p.EntryPrice, p.MarkPrice, pnl, held))
				sb.WriteString("Direction: SHORT\n")
			} else {
				sb.WriteString(fmt.Sprintf("## Open position %s — entry %.6g, mark %.6g (%+.2f%%)%s\n", coin.symbol, p.EntryPrice, p.MarkPrice, pnl, held))
				sb.WriteString("Direction: LONG\n")
			}
			sb.WriteString("Allowed actions: hold | tighten | exit\n")
		}
		if line := trendLine(coin.symbol, coin.bars); line != "" {
			sb.WriteString(line + "\n")
		}
		sb.WriteString(fundingLine(coin.funding) + "\n")
		sb.WriteString(openInterestLine(coin.oi) + "\n")
		sb.WriteString(longShortLine(coin.longShort) + "\n")
		mine := mergeCoinHeadlines(c.news, coin.coinNews, coin.symbol)
		sb.WriteString(fmt.Sprintf("Headlines mentioning %s (72h):\n", market.NewsBaseAsset(coin.symbol)))
		writeHeadlines(&sb, mine, 8, c.now)
	}
	return sb.String()
}

func mergeCoinHeadlines(global []market.NewsItem, coinSpecific []market.NewsItem, symbol string) []market.NewsItem {
	seen := make(map[string]bool)
	var out []market.NewsItem
	add := func(n market.NewsItem) {
		key := strings.ToLower(strings.TrimSpace(n.Title))
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, n)
	}
	for _, n := range global {
		if market.NewsMentions(n, symbol) {
			add(n)
		}
	}
	for _, n := range coinSpecific {
		add(n)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Published.After(out[j].Published) })
	return out
}

func writeHeadlines(sb *strings.Builder, items []market.NewsItem, max int, now time.Time) {
	if len(items) == 0 {
		sb.WriteString("- none found\n")
		return
	}
	for i, n := range items {
		if i == max {
			break
		}
		votes := ""
		if n.Positive+n.Negative+n.Important > 0 {
			votes = fmt.Sprintf(" [votes +%d/-%d, important %d]", n.Positive, n.Negative, n.Important)
		}
		sb.WriteString(fmt.Sprintf("- %.0fh ago, %s: %s%s\n", now.Sub(n.Published).Hours(), n.Source, n.Title, votes))
	}
}

// trendLine summarises a coin's daily trend from closed daily bars.
func trendLine(name string, bars []market.Kline) string {
	n := len(bars)
	if n < 51 {
		return ""
	}
	closes := make([]float64, n)
	for i, b := range bars {
		closes[i] = b.Close
	}
	last := closes[n-1]
	ema50 := emaLast(closes, 50)
	ema200Part := ""
	if n >= dailyTrendLongEMADays {
		if ema200 := emaLast(closes, dailyTrendLongEMADays); ema200 > 0 {
			ema200Part = fmt.Sprintf(" | EMA50 %+.1f%% vs EMA200", (ema50/ema200-1)*100)
		}
	}
	return fmt.Sprintf("%s daily close %.6g | 7d %+.1f%% | 30d %+.1f%% | %+.1f%% vs EMA50%s | ATR14 %.1f%% of price",
		name, last, (last/closes[n-8]-1)*100, (last/closes[n-31]-1)*100, (last/ema50-1)*100, ema200Part, wilderATR(bars, 14)/last*100)
}

// fundingLine reports the latest funding and where its 3-print mean sits in
// the coin's own recent history.
func fundingLine(f []market.FundingPoint) string {
	if len(f) < 4 {
		return "Funding: unavailable"
	}
	recent := (f[len(f)-1].Rate + f[len(f)-2].Rate + f[len(f)-3].Rate) / 3
	below := 0
	for _, p := range f {
		if p.Rate <= recent {
			below++
		}
	}
	days := float64(f[len(f)-1].Time-f[0].Time) / 86_400_000
	return fmt.Sprintf("Funding: last %.4f%%, 3-print mean %.4f%% = %.0fth percentile of the last %.0f days",
		f[len(f)-1].Rate*100, recent*100, 100*float64(below)/float64(len(f)), days)
}

func openInterestLine(oi []market.OpenInterestPoint) string {
	n := len(oi)
	if n < 2 || oi[n-2].Value <= 0 {
		return "Open interest: unavailable"
	}
	line := fmt.Sprintf("Open interest: $%.1fM, 1d %+.1f%%", oi[n-1].Value/1e6, (oi[n-1].Value/oi[n-2].Value-1)*100)
	if n >= 8 && oi[n-8].Value > 0 {
		line += fmt.Sprintf(", 7d %+.1f%%", (oi[n-1].Value/oi[n-8].Value-1)*100)
	}
	return line
}

func longShortLine(ls []market.LongShortPoint) string {
	n := len(ls)
	if n == 0 {
		return "Long/short account ratio: unavailable"
	}
	line := fmt.Sprintf("Long/short account ratio: %.2f", ls[n-1].Ratio)
	if n >= 25 {
		line += fmt.Sprintf(" (24h ago %.2f)", ls[n-25].Ratio)
	}
	return line
}
