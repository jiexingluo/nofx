package trader

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
)

// Rule-based daily trend following (risk_control.daily_trend). When enabled it
// replaces the AI entirely:
//   - entry: in the first EntryWindowHours after a daily close (00:00 UTC),
//     go long any universe coin whose close beat every close of the prior
//     BreakoutDays and sits above its TrendEMADays EMA — strongest breakout
//     first, until MaxPositions are held in total;
//   - size: the initial stop, ATRMultiple daily ATRs below the price, costs
//     RiskPerTrade of equity;
//   - exit: a resting stop order raised at every daily close to the highest
//     daily close since entry minus ATRMultiple ATRs (never lowered), and a
//     market close after MaxHoldDays. No take-profit.
//
// This is the scheme tested in /tmp/bt/bt_1y.py on crs (see the strategy.go
// comment on DailyTrend for the numbers). The 1-minute AI exits — drawdown
// close, ATR-4h trail, profit lock — are off in this mode because they would
// fight the daily stop.

// dailyTrendMinNotional is the order value the exchange will accept. The
// default is the 10 USDT that trader/binance's CheckMinNotional enforces on
// every symbol; BTC/ETH/LINK reject even that via their own exchange filter.
//
// This used to default to 5 (exchangeInfo MIN_NOTIONAL), and every signal in
// 2026-11-07 → 11-11 was then sized at 9.3–9.9 USDT and rejected by the
// trader's own 10 USDT check — the strategy could not open a position at all.
var dailyTrendMinNotional = map[string]float64{"BTCUSDT": 50, "ETHUSDT": 20, "LINKUSDT": 20}

const (
	dailyTrendDefaultMinNotional = 10.0
	// Orders are sized this much above the floor: quantity is rounded to the
	// exchange step, which cost up to 1% on 1000PEPE.
	dailyTrendMinNotionalHeadroom = 1.05
	// Enough history for the EMA's start-up bias to vanish ((49/51)^150 ≈ 0.2%).
	dailyTrendKlineLimit = 200
	// Minimum relative raise (0.1%) required before cancelling and replacing a
	// resting stop, so exchange tick-size rounding never causes hourly churn
	// (e.g. 19.152000 → 19.152017 cancelling and re-placing 19.152 every hour).
	dailyTrendStopRaiseMinStep = 0.001
	// Align daily-trend hourly cycles to 65 seconds past each UTC hour so the
	// 00:00 UTC daily close is scanned at 00:01:05 UTC instead of drifting to
	// restart-time minutes (e.g. :50 / :53).
	dailyTrendCycleOffset = 65 * time.Second
	// Skip chasing a daily breakout if live price has already jumped more than
	// 1.0 daily ATR above the 00:00 UTC closing bar.
	dailyTrendMaxChaseATR = 1.0
)

// dailyTrendConfig returns the daily trend rules (defaults filled in) and
// whether the mode is on.
func (at *AutoTrader) dailyTrendConfig() (store.DailyTrendConfig, bool) {
	if at.config.StrategyConfig == nil || at.config.StrategyConfig.RiskControl.DailyTrend == nil {
		return store.DailyTrendConfig{}, false
	}
	cfg := at.config.StrategyConfig.RiskControl.DailyTrend.WithDefaults()
	return cfg, cfg.Enabled
}

// runDailyTrendCycle is the whole decision cycle in daily trend mode.
func (at *AutoTrader) runDailyTrendCycle(ctx *kernel.Context, record *store.DecisionRecord, cfg store.DailyTrendConfig) error {
	now := time.Now().UTC()
	dayClose := now.Truncate(24 * time.Hour) // the latest daily close, 00:00 UTC

	record.SystemPrompt = "daily trend rule mode (risk_control.daily_trend): no AI call"
	record.AccountState = store.AccountSnapshot{
		TotalBalance:          ctx.Account.TotalEquity,
		AvailableBalance:      ctx.Account.AvailableBalance,
		TotalUnrealizedProfit: ctx.Account.UnrealizedPnL,
		PositionCount:         ctx.Account.PositionCount,
		InitialBalance:        at.initialBalance,
	}
	logf := func(format string, args ...interface{}) {
		msg := fmt.Sprintf(format, args...)
		at.logInfof("📅 %s", msg)
		record.ExecutionLog = append(record.ExecutionLog, msg)
	}

	api := market.NewAPIClient()
	cache := map[string][]market.Kline{}
	bars := func(symbol string) ([]market.Kline, error) {
		if b, ok := cache[symbol]; ok {
			return b, nil
		}
		raw, err := api.GetKlines(symbol, "1d", dailyTrendKlineLimit)
		if err != nil {
			return nil, err
		}
		b := closedDailyBars(raw, now)
		cache[symbol] = b
		return b, nil
	}

	held := make(map[string]bool, len(ctx.Positions))
	longs := 0
	for _, pos := range ctx.Positions {
		held[pos.Symbol] = true
		if pos.Side != "long" {
			logf("%s %s: not a long, left to its resting orders", pos.Symbol, pos.Side)
			continue
		}
		longs++
		at.manageDailyTrendPosition(pos, cfg, now, bars, logf, record)
	}

	if since := now.Sub(dayClose); since <= time.Duration(cfg.EntryWindowHours)*time.Hour {
		btcBars, btcErr := bars("BTCUSDT")
		if btcErr != nil && bearRegimeMode(cfg) != "off" {
			logf("BTC daily bars unavailable (%v), bear_regime=%s unthrottled this cycle", btcErr, bearRegimeMode(cfg))
		}
		effMaxPos, effRisk, paused, bearNote := effectiveDailyTrendLimits(cfg, btcBars)
		if bearNote != "" {
			logf("%s", bearNote)
		}

		// Quantitative extreme-greed sentiment brake (e.g. Fear & Greed >= 75).
		if !paused && cfg.MaxEntryFearGreed > 0 {
			if fg, err := market.FetchFearGreedHistory(1); err == nil && len(fg) > 0 {
				if isExtremeGreedBlocked(cfg.MaxEntryFearGreed, fg[len(fg)-1].Value) {
					paused = true
					logf("extreme greed brake (Fear & Greed %d %s >= %d): new entries paused",
						fg[len(fg)-1].Value, fg[len(fg)-1].Label, cfg.MaxEntryFearGreed)
				}
			} else if err != nil {
				logf("Fear & Greed unavailable (%v), extreme-greed brake skipped this cycle", err)
			}
		}

		var cands []dailyCandidate
		var minNotionals map[string]float64
		if !paused {
			symbols, mn := resolveDailyTrendUniverse(cfg, logf)
			minNotionals = mn
			cands = at.findDailyBreakouts(cfg, symbols, dayClose, held, bars, logf)
		}

		// One AI review per daily close; cached verdicts stay active across all
		// hourly retries in the entry window so rejected/weighted candidates keep
		// their exact AI decision on subsequent hours.
		var weights map[string]float64
		if mode := dailyReviewMode(cfg); mode != reviewOff && (len(cands) > 0 || longs > 0) {
			freshReview := false
			if at.dailyReviewedClose != dayClose.UnixMilli() {
				if verdicts := at.reviewDailyTrend(mode, cands, ctx.Positions, bars, logf, record); verdicts != nil {
					at.dailyReviewedClose = dayClose.UnixMilli()
					at.dailyReviewedVerdicts = verdicts
					freshReview = true
				}
			}
			if at.dailyReviewedClose == dayClose.UnixMilli() && len(at.dailyReviewedVerdicts) > 0 {
				switch mode {
				case reviewEnforce:
					positionsForAction := ctx.Positions
					if !freshReview {
						positionsForAction = nil
					}
					cands = at.applyReviewVerdicts(cands, positionsForAction, at.dailyReviewedVerdicts, logf, record)
				case reviewWeighted:
					positionsForAction := ctx.Positions
					if !freshReview {
						positionsForAction = nil
					}
					cands, weights = at.applyWeightedReviewVerdicts(cands, positionsForAction, at.dailyReviewedVerdicts, bars, cfg, logf, record)
				}
			}
		}
		if !paused {
			effCfg := cfg
			effCfg.MaxPositions = effMaxPos
			effCfg.RiskPerTrade = effRisk
			at.openDailyBreakouts(ctx, effCfg, cfg.RiskPerTrade, minNotionals, weights, cands, logf, record)
		}
	} else {
		logf("no entries: %.1fh since the %s close, window is %dh", since.Hours(), dayClose.Format("2006-01-02"), cfg.EntryWindowHours)
	}

	record.Success = true
	if err := at.saveDecision(record); err != nil {
		at.logWarnf("⚠ Failed to save decision record: %v", err)
	}
	return nil
}

// manageDailyTrendPosition enforces max hold and ratchets the chandelier stop.
func (at *AutoTrader) manageDailyTrendPosition(pos kernel.PositionInfo, cfg store.DailyTrendConfig, now time.Time,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{}), record *store.DecisionRecord) {
	entryMs := pos.UpdateTime // entry time from trader_positions when known
	if entryMs > 0 && now.Sub(time.UnixMilli(entryMs)) >= time.Duration(cfg.MaxHoldDays)*24*time.Hour {
		logf("%s: held %d days (max %d), closing at market", pos.Symbol, int(now.Sub(time.UnixMilli(entryMs)).Hours()/24), cfg.MaxHoldDays)
		at.closeDailyTrendPosition(pos, "max hold reached", logf, record)
		return
	}
	at.updateDailyTrendStop(pos, cfg.ATRDays, cfg.ATRMultiple, "daily stop", bars, logf, record)
}

func (at *AutoTrader) updateDailyTrendStop(pos kernel.PositionInfo, atrDays int, atrMult float64, label string,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{}), record *store.DecisionRecord) {
	b, err := bars(pos.Symbol)
	if err != nil || len(b) <= atrDays {
		logf("%s: daily bars unavailable (%v), resting stop left as is", pos.Symbol, err)
		return
	}
	atr := wilderATR(b, atrDays)
	candidate := chandelierStop(b, pos.UpdateTime, pos.EntryPrice, atr, atrMult)
	current, found, err := at.restingStopPrice(pos.Symbol, "long")
	if err != nil {
		logf("%s: could not read open orders (%v), stop left as is this cycle", pos.Symbol, err)
		return
	}
	if !shouldRaiseDailyStop(current, candidate, found) {
		return // stops only ever move up, and ignore sub-tick rounding noise
	}
	if candidate >= pos.MarkPrice {
		logf("%s: wanted %s %.6f is at/above mark %.6f, closing at market", pos.Symbol, label, candidate, pos.MarkPrice)
		at.closeDailyTrendPosition(pos, label+" already crossed", logf, record)
		return
	}
	if found {
		if err := at.trader.CancelStopLossOrders(pos.Symbol); err != nil {
			logf("%s: could not cancel the old stop (%v), keeping it", pos.Symbol, err)
			return
		}
	}
	if err := at.trader.SetStopLoss(pos.Symbol, "LONG", pos.Quantity, candidate); err != nil {
		logf("%s: failed to place stop %.6f (%v), position unprotected until next cycle", pos.Symbol, candidate, err)
		return
	}
	logf("%s: %s %.6f → %.6f (best close since entry − %.1f×ATR %.6f)", pos.Symbol, label, current, candidate, atrMult, atr)
}

func (at *AutoTrader) closeDailyTrendPosition(pos kernel.PositionInfo, why string, logf func(string, ...interface{}), record *store.DecisionRecord) {
	action := store.DecisionAction{Action: "close_long", Symbol: pos.Symbol, Quantity: pos.Quantity, Price: pos.MarkPrice,
		Reasoning: "daily trend: " + why, Timestamp: time.Now().UTC()}
	if err := at.emergencyClosePosition(pos.Symbol, "long"); err != nil {
		logf("%s: market close failed: %v", pos.Symbol, err)
		action.Error = err.Error()
	} else {
		action.Success = true
	}
	record.Decisions = append(record.Decisions, action)
}

// dailyCandidate is one breakout at the latest daily close.
type dailyCandidate struct {
	symbol     string
	closePrice float64 // the 00:00 UTC closed daily bar price (reference for chase guard)
	strength   float64 // how far the close cleared the prior high
	score      float64 // volatility-adjusted breakout strength (strength / ATR%)
	atr        float64
	reason     string
}

// findDailyBreakouts returns this close's breakouts among coins not held and
// not already traded off this close, ranked by volatility-adjusted breakout
// strength (ATR units above the prior high) descending.
func (at *AutoTrader) findDailyBreakouts(cfg store.DailyTrendConfig, symbols []string, dayClose time.Time, held map[string]bool,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{})) []dailyCandidate {
	var found []dailyCandidate
	lastExit := at.lastExitBySymbol()
	closeMs := dayClose.UnixMilli()
	for _, sym := range symbols {
		if held[sym] || lastExit[sym] >= closeMs {
			continue // held, or already traded off this close (no same-day re-entry)
		}
		b, err := bars(sym)
		if err != nil {
			logf("%s: daily bars unavailable: %v", sym, err)
			continue
		}
		if len(b) == 0 || b[len(b)-1].CloseTime < closeMs-1 {
			continue // the bar for this close is not in yet
		}
		closes := make([]float64, len(b))
		for i, k := range b {
			closes[i] = k.Close
		}
		if ok, strength := dailyBreakout(closes, cfg.BreakoutDays, cfg.TrendEMADays); ok {
			last := closes[len(closes)-1]
			atr := wilderATR(b, cfg.ATRDays)
			score := dailyBreakoutScore(strength, last, atr)
			found = append(found, dailyCandidate{symbol: sym, closePrice: last, strength: strength, score: score, atr: atr,
				reason: fmt.Sprintf("daily close %.6f > %d-day high %.6f (+%.2f%%, %.2f×ATR) and above EMA%d",
					last, cfg.BreakoutDays, last/(1+strength), 100*strength, score, cfg.TrendEMADays)})
		}
	}
	if len(found) == 0 {
		logf("no breakout at the %s close", dayClose.Format("2006-01-02"))
	}
	sort.Slice(found, func(i, j int) bool {
		if found[i].score != found[j].score {
			return found[i].score > found[j].score
		}
		return found[i].strength > found[j].strength
	})
	return found
}

// openDailyBreakouts fills free slots with the candidates, in order.
// Optional per-symbol weights (from AI weighted review) scale RiskPerTrade.
// baseRisk is the unthrottled config RiskPerTrade used to bound min-notional
// floor top-ups so small accounts are not locked out during bear throttling.
func (at *AutoTrader) openDailyBreakouts(ctx *kernel.Context, cfg store.DailyTrendConfig, baseRisk float64,
	minNotionals map[string]float64, weights map[string]float64, cands []dailyCandidate,
	logf func(string, ...interface{}), record *store.DecisionRecord) {
	if len(cands) == 0 {
		return
	}
	slots := cfg.MaxPositions - len(ctx.Positions)
	available := ctx.Account.AvailableBalance
	for _, c := range cands {
		if slots <= 0 {
			logf("%s: breakout (+%.2f%% over the %d-day high) skipped, %d of %d positions in use",
				c.symbol, 100*c.strength, cfg.BreakoutDays, cfg.MaxPositions-slots, cfg.MaxPositions)
			continue
		}
		symCfg := cfg
		reason := c.reason
		aiWeight := 1.0
		if w, ok := weights[c.symbol]; ok && w > 0 {
			aiWeight = w
			if w != 1.0 {
				symCfg.RiskPerTrade = cfg.RiskPerTrade * w
				reason = fmt.Sprintf("%s [AI weight %.2fx]", reason, w)
			}
		}
		maxFloorRisk := dailyTrendFloorRiskCap(baseRisk, symCfg.RiskPerTrade, aiWeight)
		if at.openDailyTrendPosition(c.symbol, c.closePrice, c.atr, reason, symCfg, maxFloorRisk, minNotionals, ctx.Account.TotalEquity, &available, logf, record) {
			slots--
		}
	}
}

// applyReviewVerdicts acts on the AI's verdicts in enforce mode: rejected
// candidates are dropped and "exit" positions are closed at market.
func (at *AutoTrader) applyReviewVerdicts(cands []dailyCandidate, positions []kernel.PositionInfo, verdicts map[string]reviewVerdict,
	logf func(string, ...interface{}), record *store.DecisionRecord) []dailyCandidate {
	kept := cands[:0]
	for _, c := range cands {
		if v, ok := verdicts[c.symbol]; ok && v.Action == "reject" {
			logf("%s: breakout dropped by the AI review: %s", c.symbol, v.Reasoning)
			continue
		}
		kept = append(kept, c)
	}
	for _, p := range positions {
		if v, ok := verdicts[p.Symbol]; ok && p.Side == "long" && v.Action == "exit" {
			at.closeDailyTrendPosition(p, "AI review exit: "+v.Reasoning, logf, record)
		}
	}
	return kept
}

// applyWeightedReviewVerdicts applies graded sentiment/news weights in
// "weighted" mode: high-confidence rejects drop candidates, lower-confidence
// rejects or cautions halve size (0.5x), boosts raise size (1.25x), and open
// positions either tighten stops (2xATR) or close on high-confidence exits.
func (at *AutoTrader) applyWeightedReviewVerdicts(cands []dailyCandidate, positions []kernel.PositionInfo,
	verdicts map[string]reviewVerdict, bars func(string) ([]market.Kline, error), cfg store.DailyTrendConfig,
	logf func(string, ...interface{}), record *store.DecisionRecord) ([]dailyCandidate, map[string]float64) {
	kept := make([]dailyCandidate, 0, len(cands))
	weights := make(map[string]float64, len(cands))
	for _, c := range cands {
		v, ok := verdicts[c.symbol]
		if !ok {
			kept = append(kept, c)
			continue
		}
		w, drop, downgraded := weightedCandidateOutcome(v)
		if drop {
			logf("%s: breakout vetoed by AI weighted review (%s %d%%): %s", c.symbol, v.Action, v.Confidence, v.Reasoning)
			continue
		}
		if downgraded {
			logf("%s: AI reject (%d%% < %d%%) downgraded to %.2fx caution weight: %s",
				c.symbol, v.Confidence, weightedRejectMinConfidence, w, v.Reasoning)
		} else if w != 1.0 {
			logf("%s: AI weighted review applied %.2fx weight (%s %d%%): %s", c.symbol, w, v.Action, v.Confidence, v.Reasoning)
		}
		weights[c.symbol] = w
		kept = append(kept, c)
	}
	tightMult := math.Min(cfg.ATRMultiple, weightedTightStopATRMultiple)
	for _, p := range positions {
		if p.Side != "long" {
			continue
		}
		v, ok := verdicts[p.Symbol]
		if !ok {
			continue
		}
		closeNow, tighten, downgraded := weightedPositionOutcome(v)
		switch {
		case closeNow:
			at.closeDailyTrendPosition(p, fmt.Sprintf("AI weighted exit (%d%%): %s", v.Confidence, v.Reasoning), logf, record)
		case tighten:
			if downgraded {
				logf("%s: AI exit (%d%% < %d%%) downgraded to %.1f×ATR stop tighten: %s",
					p.Symbol, v.Confidence, weightedExitMinConfidence, tightMult, v.Reasoning)
			} else {
				logf("%s: AI review tightening stop to %.1f×ATR (%d%%): %s", p.Symbol, tightMult, v.Confidence, v.Reasoning)
			}
			at.updateDailyTrendStop(p, cfg.ATRDays, tightMult, "AI-tightened stop", bars, logf, record)
		}
	}
	return kept, weights
}

func isExtremeGreedBlocked(maxFearGreed, currentValue int) bool {
	return maxFearGreed > 0 && currentValue >= maxFearGreed
}

// isIntradayChaseTooFar blocks chasing a breakout when live price has already
// surged more than dailyTrendMaxChaseATR (1.0 daily ATR) above the 00:00 UTC
// closing bar (e.g. FIGHTUSDT +28.2% / +2.72xATR after a 50m delay).
func isIntradayChaseTooFar(livePrice, dailyClose, atr float64) bool {
	return dailyClose > 0 && atr > 0 && (livePrice-dailyClose) > dailyTrendMaxChaseATR*atr
}

// nextAlignedCycleDelay returns how long to sleep so the next cycle lands at
// (UTC interval boundary + offset), e.g. :01:05 past each UTC hour for a 1h
// interval, preventing restart-time drift away from the 00:00 UTC daily close.
func nextAlignedCycleDelay(now time.Time, interval, offset time.Duration) time.Duration {
	if interval <= 0 {
		return time.Minute
	}
	nowUTC := now.UTC()
	next := nowUTC.Truncate(interval).Add(offset)
	if next.Sub(nowUTC) < 30*time.Second {
		next = next.Add(interval)
	}
	return next.Sub(nowUTC)
}

func (at *AutoTrader) openDailyTrendPosition(symbol string, dailyClose, atr float64, reason string, cfg store.DailyTrendConfig,
	maxFloorRisk float64, minNotionals map[string]float64, equity float64, available *float64, logf func(string, ...interface{}), record *store.DecisionRecord) bool {
	price, err := at.trader.GetMarketPrice(symbol)
	if err != nil || price <= 0 || atr <= 0 {
		logf("%s: no price/ATR (price %.6f, atr %.6f, err %v), skipped", symbol, price, atr, err)
		return false
	}
	if isIntradayChaseTooFar(price, dailyClose, atr) {
		logf("%s: price %.6f already +%.1f%% (+%.2f×ATR) above daily close %.6f, skipping chase",
			symbol, price, 100*(price/dailyClose-1), (price-dailyClose)/atr, dailyClose)
		return false
	}
	stop := price - cfg.ATRMultiple*atr
	if stop <= 0 {
		logf("%s: stop %.6f would be below zero, skipped", symbol, stop)
		return false
	}

	minNotional := symbolDailyTrendMinNotional(symbol, minNotionals)
	floor := minNotional * dailyTrendMinNotionalHeadroom
	rawNotional := dailyTrendNotional(equity, cfg.RiskPerTrade, price, atr, cfg.ATRMultiple)
	notional, ok := dailyTrendSizedNotionalWithCap(equity, cfg.RiskPerTrade, maxFloorRisk, price, atr, cfg.ATRMultiple, minNotional)
	if !ok {
		logf("%s: breakout, but %.2f USDT at %.1f%% risk is under the %.2f USDT floor and topping up would risk %.2f%% (cap %.1f%%), skipped",
			symbol, rawNotional, 100*cfg.RiskPerTrade,
			floor, 100*floor*(cfg.ATRMultiple*atr/price)/equity, 100*maxFloorRisk)
		return false
	}
	if rawNotional < floor {
		logf("%s: %.2f USDT at %.1f%% risk is under the exchange minimum, opening at %.2f USDT instead",
			symbol, rawNotional, 100*cfg.RiskPerTrade, notional)
	}
	if capped, wasCapped := at.enforcePositionValueRatio(notional, equity, symbol); wasCapped {
		notional = capped
	}
	leverage := at.dailyTrendLeverage(symbol)
	marginFactor := marginOverheadFactor/float64(leverage) + takerFeeRate
	if affordable := *available / marginFactor * positionSizeSafetyFactor; notional > affordable {
		notional = affordable
		if notional < minNotional {
			logf("%s: only %.2f USDT margin available, under the %.0f USDT order minimum, skipped", symbol, notional, minNotional)
			return false
		}
	}
	quantity := notional / price
	if quantity*price < minNotional {
		// Quantity rounding to the exchange step can land under the floor.
		quantity = notional * dailyTrendMinNotionalHeadroom / price
	}
	action := store.DecisionAction{Action: "open_long", Symbol: symbol, Quantity: quantity, Leverage: leverage, Price: price,
		StopLoss: stop, Reasoning: "daily trend: " + reason, Timestamp: time.Now().UTC()}
	defer func() { record.Decisions = append(record.Decisions, action) }()

	if err := at.trader.SetMarginMode(symbol, at.config.IsCrossMargin); err != nil {
		logf("%s: set margin mode failed (%v), continuing", symbol, err)
	}
	order, err := at.trader.OpenLong(symbol, quantity, leverage)
	if err != nil {
		logf("%s: open failed: %v", symbol, err)
		action.Error = err.Error()
		return false
	}
	if orderID, ok := order["orderId"].(int64); ok {
		action.OrderID = orderID
	}
	at.recordAndConfirmOrder(order, symbol, "open_long", quantity, price, leverage, 0)
	at.positionFirstSeenTime[symbol+"_long"] = time.Now().UnixMilli()

	if err := at.trader.SetStopLoss(symbol, "LONG", quantity, stop); err != nil {
		// Never hold a position this mode cannot protect.
		logf("%s: stop placement failed (%v), closing instead of holding it unprotected", symbol, err)
		if cerr := at.emergencyClosePosition(symbol, "long"); cerr != nil {
			logf("%s: emergency close also failed: %v", symbol, cerr)
		}
		action.Error = "stop placement failed: " + err.Error()
		return false
	}
	*available -= notional * marginFactor
	action.Success = true
	logf("%s: opened long %.6f @ ~%.6f (%.2f USDT, %dx), stop %.6f (%.1f×ATR %.6f, %.1f%% below); %s",
		symbol, quantity, price, notional, leverage, stop, cfg.ATRMultiple, atr, 100*(price-stop)/price, reason)
	return true
}

func (at *AutoTrader) dailyTrendLeverage(symbol string) int {
	lev := 5
	if at.config.StrategyConfig != nil {
		rc := at.config.StrategyConfig.RiskControl
		lev = rc.AltcoinMaxLeverage
		if symbol == "BTCUSDT" || symbol == "ETHUSDT" {
			lev = rc.BTCETHMaxLeverage
		}
	}
	if lev <= 0 {
		lev = 5
	}
	return lev
}

// lastExitBySymbol maps symbol → most recent exit time among this trader's
// recent closed positions.
func (at *AutoTrader) lastExitBySymbol() map[string]int64 {
	out := map[string]int64{}
	if at.store == nil {
		return out
	}
	closed, err := at.store.Position().GetClosedPositions(at.id, 200)
	if err != nil {
		at.logWarnf("⚠️ daily trend: could not read closed positions: %v", err)
		return out
	}
	for _, p := range closed {
		if p.ExitTime > out[p.Symbol] {
			out[p.Symbol] = p.ExitTime
		}
	}
	return out
}

// closedDailyBars drops the still-forming bar the exchange returns last.
func closedDailyBars(bars []market.Kline, now time.Time) []market.Kline {
	n := len(bars)
	for n > 0 && bars[n-1].CloseTime >= now.UnixMilli() {
		n--
	}
	return bars[:n]
}

// dailyBreakout reports whether the last close beat every close of the prior
// breakoutDays and the emaDays EMA, and by how much it cleared that high.
func dailyBreakout(closes []float64, breakoutDays, emaDays int) (bool, float64) {
	n := len(closes)
	if n < breakoutDays+1 || n < emaDays {
		return false, 0
	}
	last := closes[n-1]
	high := closes[n-1-breakoutDays]
	for _, c := range closes[n-breakoutDays : n-1] {
		high = math.Max(high, c)
	}
	if last <= high || last <= emaLast(closes, emaDays) {
		return false, 0
	}
	return true, last/high - 1
}

// emaLast is the final value of an EMA seeded with the first close.
func emaLast(closes []float64, period int) float64 {
	a := 2 / float64(period+1)
	e := closes[0]
	for _, c := range closes[1:] {
		e = a*c + (1-a)*e
	}
	return e
}

// wilderATR seeds with the mean of the first n true ranges, then smooths.
func wilderATR(bars []market.Kline, n int) float64 {
	if n <= 0 || len(bars) <= n {
		return 0
	}
	var atr float64
	for i := 1; i < len(bars); i++ {
		h, l, pc := bars[i].High, bars[i].Low, bars[i-1].Close
		tr := math.Max(h-l, math.Max(math.Abs(h-pc), math.Abs(l-pc)))
		if i <= n {
			atr += tr / float64(n)
		} else {
			atr = (atr*float64(n-1) + tr) / float64(n)
		}
	}
	return atr
}

// chandelierStop is the best of the entry price and every daily close since
// entry, minus mult ATRs.
func chandelierStop(bars []market.Kline, entryMs int64, entryPrice, atr, mult float64) float64 {
	best := entryPrice
	for _, b := range bars {
		if b.CloseTime > entryMs && b.Close > best {
			best = b.Close
		}
	}
	return best - mult*atr
}

// dailyTrendFloorRiskCap returns the maximum equity fraction a min-notional
// floor top-up is allowed to risk. Decouples bear-regime risk halving from
// locking out small accounts: approve/boost signals can top up to 3.0% (or
// 2×effectiveRisk when higher), while AI caution signals stay tighter at 2.0%.
func dailyTrendFloorRiskCap(baseRisk, effectiveRisk, aiWeight float64) float64 {
	if aiWeight > 0 && aiWeight < 1.0 {
		return math.Min(0.02, 2*baseRisk*aiWeight)
	}
	bearBaseCap := math.Min(0.03, 1.5*baseRisk)
	return math.Max(2*effectiveRisk, bearBaseCap)
}

// dailyTrendSizedNotional returns the notional to trade: the risk-sized one,
// or the exchange minimum when that is below it, as long as trading the
// minimum never risks more than twice RiskPerTrade. ok is false when no size
// both reaches the minimum and stays inside that ceiling.
func dailyTrendSizedNotional(equity, riskFraction, price, atr, mult, minNotional float64) (float64, bool) {
	return dailyTrendSizedNotionalWithCap(equity, riskFraction, 2*riskFraction, price, atr, mult, minNotional)
}

func dailyTrendSizedNotionalWithCap(equity, riskFraction, maxFloorRisk, price, atr, mult, minNotional float64) (float64, bool) {
	notional := dailyTrendNotional(equity, riskFraction, price, atr, mult)
	if notional <= 0 {
		return 0, false
	}
	floor := minNotional * dailyTrendMinNotionalHeadroom
	if notional >= floor {
		return notional, true
	}
	riskAtFloor := floor * (mult * atr / price) / equity
	if riskAtFloor > maxFloorRisk {
		return 0, false
	}
	return floor, true
}

// dailyTrendNotional sizes a position so that a stop mult ATRs below price
// costs riskFraction of equity.
func dailyTrendNotional(equity, riskFraction, price, atr, mult float64) float64 {
	if price <= 0 || atr <= 0 || mult <= 0 {
		return 0
	}
	return equity * riskFraction / (mult * atr / price)
}

// shouldRaiseDailyStop reports whether a resting stop should be replaced with
// candidate. An unprotected position (!found) always places a stop; an existing
// stop is only moved up when the raise clears dailyTrendStopRaiseMinStep, which
// prevents hourly cancel/replace churn caused by exchange tick-size rounding.
func shouldRaiseDailyStop(current, candidate float64, found bool) bool {
	if candidate <= 0 {
		return false
	}
	if !found {
		return true
	}
	return candidate > current*(1+dailyTrendStopRaiseMinStep)
}

// dailyBreakoutScore measures breakout strength in units of daily ATR
// (strength / ATR%), favouring clean trend breakouts over noisy high-ATR spikes.
func dailyBreakoutScore(strength, closePrice, atr float64) float64 {
	if closePrice > 0 && atr > 0 {
		return strength / (atr / closePrice)
	}
	return strength
}

func bearRegimeMode(cfg store.DailyTrendConfig) string {
	switch strings.ToLower(strings.TrimSpace(cfg.BearRegime)) {
	case "half":
		return "half"
	case "pause":
		return "pause"
	default:
		return "off"
	}
}

// effectiveDailyTrendLimits applies cfg.BearRegime when BTC's latest closed
// daily bar sits at or below its TrendEMADays EMA.
func effectiveDailyTrendLimits(cfg store.DailyTrendConfig, btcBars []market.Kline) (maxPos int, risk float64, paused bool, note string) {
	maxPos, risk = cfg.MaxPositions, cfg.RiskPerTrade
	mode := bearRegimeMode(cfg)
	if mode == "off" || len(btcBars) < cfg.TrendEMADays {
		return maxPos, risk, false, ""
	}
	closes := make([]float64, len(btcBars))
	for i, b := range btcBars {
		closes[i] = b.Close
	}
	last := closes[len(closes)-1]
	ema := emaLast(closes, cfg.TrendEMADays)
	if last > ema {
		return maxPos, risk, false, ""
	}
	switch mode {
	case "pause":
		return 0, 0, true, fmt.Sprintf("BTC bear regime (close %.1f <= EMA%d %.1f): new entries paused", last, cfg.TrendEMADays, ema)
	case "half":
		effPos := maxPos / 2
		if effPos < 1 {
			effPos = 1
		}
		effRisk := risk * 0.5
		return effPos, effRisk, false, fmt.Sprintf("BTC bear regime (close %.1f <= EMA%d %.1f): throttling to max %d positions, %.2f%% risk",
			last, cfg.TrendEMADays, ema, effPos, 100*effRisk)
	default:
		return maxPos, risk, false, ""
	}
}

func resolveDailyTrendUniverse(cfg store.DailyTrendConfig, logf func(string, ...interface{})) ([]string, map[string]float64) {
	if cfg.TopVolumeLimit <= 0 {
		return cfg.Symbols, nil
	}
	perps, err := market.FetchBinanceLiquidPerps(cfg.TopVolumeLimit)
	if err != nil || len(perps) == 0 {
		logf("dynamic top-%d universe unavailable (%v), falling back to %d static symbols", cfg.TopVolumeLimit, err, len(cfg.Symbols))
		return cfg.Symbols, nil
	}
	syms := make([]string, 0, len(perps))
	minNotionals := make(map[string]float64, len(perps))
	for _, p := range perps {
		syms = append(syms, p.Symbol)
		if p.MinNotional > 0 {
			minNotionals[p.Symbol] = p.MinNotional
		}
	}
	return syms, minNotionals
}

func symbolDailyTrendMinNotional(symbol string, dynamic map[string]float64) float64 {
	floor := dailyTrendDefaultMinNotional
	if v := dailyTrendMinNotional[symbol]; v > floor {
		floor = v
	}
	if dynamic != nil {
		if v := dynamic[symbol]; v > floor {
			floor = v
		}
	}
	return floor
}
