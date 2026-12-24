package trader

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"nofx/kernel"
	"nofx/market"
	"nofx/store"
)

// Rule-based daily trend following (risk_control.daily_trend). When enabled it
// replaces the AI trading loop with a V5 Three-Regime All-Weather Engine:
//   - Bull regime (BTC > EMA50 & F&G < max_entry_fear_greed): in the first
//     EntryWindowHours after a daily close (00:00 UTC), go long any universe
//     coin whose close beat every close of the prior BreakoutDays and sits
//     above its TrendEMADays EMA — strongest breakout first, until MaxPositions
//     are held in total. Also immediately market-closes any open short
//     positions on BTC > EMA50 ("bull_flip" protection).
//   - Shallow Pullback (BTC <= EMA50 & BTC EMA50 >= EMA200): pause new
//     directional entries while trailing stops manage existing positions.
//   - Structural Death Cross (BTC < EMA50 & BTC EMA50 < EMA200): zero new
//     altcoin breakout longs; when bear_regime == "short_majors" (and
//     !disable_shorts & F&G >= short_min_fear_greed), scan ShortSymbols for
//     short signals (pullback / breakdown / hybrid), filter deeply negative
//     funding, and trail stops downward.
//
// The 1-minute AI exits — drawdown close, ATR-4h trail, profit lock — are off
// in this mode because they would fight the daily chandelier stops.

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
	// Enough daily history for EMA200 start-up bias to vanish
	// ((199/201)^498 ≈ 0.69%) while staying inside Binance's weight=2 tier (<500).
	dailyTrendKlineLimit = 499
	// Long-term macro EMA period for structural Death Cross detection.
	dailyTrendLongEMADays = 200
	// Short pullback EMA periods (EMA10 bounce rejection in EMA20 < EMA50 downtrend).
	dailyTrendShortEMAFast = 10
	dailyTrendShortEMAMid  = 20
	// Number of recent funding prints fetched to sum trailing 24h daily funding
	// (covers 8h, 4h, and 1h settlement intervals cleanly).
	dailyTrendFundingHistoryLimit = 30
	// Minimum relative stop move (0.1%) required before cancelling and replacing
	// a resting stop, so exchange tick-size rounding never causes hourly churn
	// (e.g. 19.152000 → 19.152017 cancelling and re-placing 19.152 every hour).
	dailyTrendStopRaiseMinStep = 0.001
	// Align daily-trend hourly cycles to 65 seconds past each UTC hour so the
	// 00:00 UTC daily close is scanned at 00:01:05 UTC instead of drifting to
	// restart-time minutes (e.g. :50 / :53).
	dailyTrendCycleOffset = 65 * time.Second
	// Skip chasing a daily signal if live price has already moved more than
	// 1.0 daily ATR past the 00:00 UTC closing bar in the trade's direction.
	dailyTrendMaxChaseATR = 1.0
	// Fee buffer applied when locking a stop at breakeven after reaching +BreakevenR
	// (0.2% covers round-trip taker fees + slippage: entry*1.002 for longs, entry*0.998 for shorts).
	dailyTrendBreakevenFeeBuffer = 0.002
)

type dailyTrendRegime string

const (
	regimeBull            dailyTrendRegime = "bull"
	regimeShallowPullback dailyTrendRegime = "shallow_pullback"
	regimeDeathCross      dailyTrendRegime = "death_cross"
	regimeUnknown         dailyTrendRegime = "unknown"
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

	mode := bearRegimeMode(cfg)
	hasOpenShort := false
	for _, pos := range ctx.Positions {
		if normalizeDailyTrendSide(pos.Side) == "short" {
			hasOpenShort = true
			break
		}
	}

	var btcBars []market.Kline
	var btcErr error
	if mode != "off" || hasOpenShort {
		btcBars, btcErr = bars("BTCUSDT")
	}
	bullFlip, btcLast, btcEMA := false, 0.0, 0.0
	if btcErr == nil {
		bullFlip, btcLast, btcEMA = isBTCBullFlip(btcBars, cfg.TrendEMADays)
	}

	// Track all symbols held at start of cycle across BOTH sides so we never
	// hold long+short on the same symbol or flip sides in the same cycle.
	held := make(map[string]bool, len(ctx.Positions))
	activePositions := make([]kernel.PositionInfo, 0, len(ctx.Positions))
	openShorts := 0
	for _, pos := range ctx.Positions {
		held[pos.Symbol] = true
		side := strings.ToLower(strings.TrimSpace(pos.Side))
		if side != "long" && side != "short" {
			logf("%s %s: unsupported position side, left to its resting orders", pos.Symbol, pos.Side)
			activePositions = append(activePositions, pos)
			continue
		}
		// Bull-flip protection runs on EVERY cycle (outside EntryWindowHours too)
		// so a restart/outage during 00:00–04:00 UTC never leaves shorts open in a bull market.
		if side == "short" && bullFlip {
			logf("%s short: bull_flip (BTC close %.1f > EMA%d %.1f), closing at market",
				pos.Symbol, btcLast, cfg.TrendEMADays, btcEMA)
			if at.closeDailyTrendPosition(pos, fmt.Sprintf("bull_flip (BTC %.1f > EMA%d %.1f)", btcLast, cfg.TrendEMADays, btcEMA), logf, record) {
				continue
			}
			activePositions = append(activePositions, pos)
			openShorts++
			continue
		}
		if at.manageDailyTrendPosition(pos, cfg, now, bars, logf, record) {
			continue
		}
		activePositions = append(activePositions, pos)
		if side == "short" {
			openShorts++
		}
	}

	if since := now.Sub(dayClose); since <= time.Duration(cfg.EntryWindowHours)*time.Hour {
		var cands []dailyCandidate
		var minNotionals map[string]float64
		effMaxPos, effRisk, paused := cfg.MaxPositions, cfg.RiskPerTrade, false
		entrySlots := 0

		if mode == "short_majors" {
			if btcErr != nil {
				paused = true
				logf("BTC daily bars unavailable (%v), short_majors regime paused safely this cycle", btcErr)
			} else {
				regime, last, emaFast, ema200, ok := classifyDailyTrendRegime(btcBars, cfg.TrendEMADays)
				if !ok {
					paused = true
					logf("BTC daily bars insufficient for EMA%d (%d < %d), short_majors regime paused safely",
						dailyTrendLongEMADays, len(btcBars), dailyTrendLongEMADays)
				} else {
					switch regime {
					case regimeBull:
						logf("BTC bull regime (close %.1f > EMA%d %.1f, EMA%d %.1f): long breakout engine active",
							last, cfg.TrendEMADays, emaFast, dailyTrendLongEMADays, ema200)
						if cfg.MaxEntryFearGreed > 0 {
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
						if !paused {
							symbols, mn := resolveDailyTrendUniverse(cfg, logf)
							minNotionals = mn
							cands = at.findDailyBreakouts(cfg, symbols, dayClose, held, bars, logf)
							entrySlots = effMaxPos - len(activePositions)
						}
					case regimeShallowPullback:
						paused = true
						logf("BTC shallow pullback (close %.1f <= EMA%d %.1f, EMA%d >= EMA%d %.1f): new entries paused",
							last, cfg.TrendEMADays, emaFast, cfg.TrendEMADays, dailyTrendLongEMADays, ema200)
					case regimeDeathCross:
						logf("BTC death-cross bear regime (close %.1f < EMA%d %.1f < EMA%d %.1f): long breakouts disabled, short_majors active",
							last, cfg.TrendEMADays, emaFast, dailyTrendLongEMADays, ema200)
						if at.shortsDisabled() {
							paused = true
							logf("short_majors blocked: %s", shortsDisabledReason)
						} else if cfg.ShortMinFearGreed > 0 {
							fg, err := market.FetchFearGreedHistory(1)
							if err != nil || len(fg) == 0 {
								paused = true
								logf("Fear & Greed unavailable (%v), short entries paused safely this cycle", err)
							} else if isExtremeFearShortBlocked(cfg.ShortMinFearGreed, fg[len(fg)-1].Value) {
								paused = true
								logf("extreme fear capitulation brake (Fear & Greed %d %s < %d): new short entries paused",
									fg[len(fg)-1].Value, fg[len(fg)-1].Label, cfg.ShortMinFearGreed)
							}
						}
						if !paused {
							minNotionals = resolveDailyTrendMinNotionals(cfg, logf)
							cands = at.findDailyShortSignals(cfg, dayClose, now, held, bars, market.FetchFundingHistory, logf)
							entrySlots = shortEntrySlots(cfg, len(activePositions), openShorts)
						}
					}
				}
			}
		} else {
			if btcErr != nil && mode != "off" {
				logf("BTC daily bars unavailable (%v), bear_regime=%s unthrottled this cycle", btcErr, mode)
			}
			var bearNote string
			effMaxPos, effRisk, paused, bearNote = effectiveDailyTrendLimits(cfg, btcBars)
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

			if !paused {
				symbols, mn := resolveDailyTrendUniverse(cfg, logf)
				minNotionals = mn
				cands = at.findDailyBreakouts(cfg, symbols, dayClose, held, bars, logf)
				entrySlots = effMaxPos - len(activePositions)
			}
		}

		// One AI review per daily close; cached verdicts stay active across all
		// hourly retries in the entry window so rejected/weighted candidates keep
		// their exact AI decision on subsequent hours.
		var weights map[string]float64
		if reviewMode := dailyReviewMode(cfg); reviewMode != reviewOff && (len(cands) > 0 || len(activePositions) > 0) {
			freshReview := false
			if at.dailyReviewedClose != dayClose.UnixMilli() {
				if verdicts := at.reviewDailyTrend(reviewMode, cands, activePositions, bars, logf, record); verdicts != nil {
					at.dailyReviewedClose = dayClose.UnixMilli()
					at.dailyReviewedVerdicts = verdicts
					freshReview = true
				}
			}
			if at.dailyReviewedClose == dayClose.UnixMilli() && len(at.dailyReviewedVerdicts) > 0 {
				switch reviewMode {
				case reviewEnforce:
					positionsForAction := activePositions
					if !freshReview {
						positionsForAction = nil
					}
					cands = at.applyReviewVerdicts(cands, positionsForAction, at.dailyReviewedVerdicts, bars, cfg, logf, record)
				case reviewWeighted:
					positionsForAction := activePositions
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
			at.openDailyBreakouts(ctx, effCfg, cfg.RiskPerTrade, entrySlots, minNotionals, weights, cands, logf, record)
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

// manageDailyTrendPosition enforces max hold and ratchets the chandelier stop
// for both long and short positions. Returns true if the position was closed.
func (at *AutoTrader) manageDailyTrendPosition(pos kernel.PositionInfo, cfg store.DailyTrendConfig, now time.Time,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{}), record *store.DecisionRecord) bool {
	entryMs := pos.UpdateTime // entry time from trader_positions when known
	if entryMs > 0 && now.Sub(time.UnixMilli(entryMs)) >= time.Duration(cfg.MaxHoldDays)*24*time.Hour {
		logf("%s %s: held %d days (max %d), closing at market",
			pos.Symbol, normalizeDailyTrendSide(pos.Side), int(now.Sub(time.UnixMilli(entryMs)).Hours()/24), cfg.MaxHoldDays)
		return at.closeDailyTrendPosition(pos, "max hold reached", logf, record)
	}
	atrMult := dailyTrendATRMultipleForSide(cfg, pos.Side)
	return at.updateDailyTrendStop(pos, cfg, atrMult, "daily stop", bars, logf, record)
}

func (at *AutoTrader) updateDailyTrendStop(pos kernel.PositionInfo, cfg store.DailyTrendConfig, atrMult float64, label string,
	bars func(string) ([]market.Kline, error), logf func(string, ...interface{}), record *store.DecisionRecord) bool {
	side := normalizeDailyTrendSide(pos.Side)
	b, err := bars(pos.Symbol)
	if err != nil || len(b) <= cfg.ATRDays {
		logf("%s %s: daily bars unavailable (%v), resting stop left as is", pos.Symbol, side, err)
		return false
	}
	atr := wilderATR(b, cfg.ATRDays)
	if atr <= 0 {
		logf("%s %s: zero ATR, resting stop left as is", pos.Symbol, side)
		return false
	}
	// Always compute 1R using the position's base stop multiple (not an AI-tightened
	// 2.0x multiple) so breakeven triggers at true initial risk.
	baseATRMult := dailyTrendATRMultipleForSide(cfg, side)
	candidate, breakevenApplied := chandelierStopWithBreakeven(side, b, pos.UpdateTime, pos.EntryPrice, atr, atrMult, cfg.ATRDays, baseATRMult, cfg.BreakevenR)
	current, found, err := at.restingStopPrice(pos.Symbol, side)
	if err != nil {
		logf("%s %s: could not read open orders (%v), stop left as is this cycle", pos.Symbol, side, err)
		return false
	}
	if !shouldTightenDailyStop(side, current, candidate, found) {
		return false // stops only tighten in the position's favor, ignoring sub-tick rounding noise
	}
	effectiveLabel := label
	if breakevenApplied {
		effectiveLabel = label + " (breakeven lock)"
	}
	if stopWouldTriggerNow(side, candidate, pos.MarkPrice) {
		if side == "short" {
			logf("%s short: wanted %s %.6f is at/below mark %.6f, closing at market", pos.Symbol, effectiveLabel, candidate, pos.MarkPrice)
		} else {
			logf("%s: wanted %s %.6f is at/above mark %.6f, closing at market", pos.Symbol, effectiveLabel, candidate, pos.MarkPrice)
		}
		return at.closeDailyTrendPosition(pos, effectiveLabel+" already crossed", logf, record)
	}
	if found {
		if err := at.trader.CancelStopLossOrders(pos.Symbol); err != nil {
			logf("%s %s: could not cancel the old stop (%v), keeping it", pos.Symbol, side, err)
			return false
		}
	}
	if err := at.trader.SetStopLoss(pos.Symbol, strings.ToUpper(side), pos.Quantity, candidate); err != nil {
		logf("%s %s: failed to place stop %.6f (%v), position unprotected until next cycle", pos.Symbol, side, candidate, err)
		return false
	}
	if breakevenApplied {
		if side == "short" {
			logf("%s short: %s %.6f → %.6f (breakeven lock -%.1f%% after +%.1fR move)",
				pos.Symbol, label, current, candidate, dailyTrendBreakevenFeeBuffer*100, cfg.BreakevenR)
		} else {
			logf("%s: %s %.6f → %.6f (breakeven lock +%.1f%% after +%.1fR move)",
				pos.Symbol, label, current, candidate, dailyTrendBreakevenFeeBuffer*100, cfg.BreakevenR)
		}
	} else if side == "short" {
		logf("%s short: %s %.6f → %.6f (best low close since entry + %.1f×ATR %.6f)", pos.Symbol, label, current, candidate, atrMult, atr)
	} else {
		logf("%s: %s %.6f → %.6f (best close since entry − %.1f×ATR %.6f)", pos.Symbol, label, current, candidate, atrMult, atr)
	}
	return false
}

func (at *AutoTrader) closeDailyTrendPosition(pos kernel.PositionInfo, why string, logf func(string, ...interface{}), record *store.DecisionRecord) bool {
	side := normalizeDailyTrendSide(pos.Side)
	actionName := "close_long"
	if side == "short" {
		actionName = "close_short"
	}
	action := store.DecisionAction{Action: actionName, Symbol: pos.Symbol, Quantity: pos.Quantity, Price: pos.MarkPrice,
		Reasoning: "daily trend: " + why, Timestamp: time.Now().UTC()}
	if err := at.emergencyClosePosition(pos.Symbol, side); err != nil {
		logf("%s %s: market close failed: %v", pos.Symbol, side, err)
		action.Error = err.Error()
		record.Decisions = append(record.Decisions, action)
		return false
	}
	action.Success = true
	record.Decisions = append(record.Decisions, action)
	return true
}

// dailyCandidate is one long breakout or short bear-regime signal at the latest daily close.
type dailyCandidate struct {
	symbol     string
	side       string  // "long" (default when empty) or "short"
	closePrice float64 // the 00:00 UTC closed daily bar price (reference for chase guard)
	strength   float64 // raw signal strength fraction
	score      float64 // volatility-adjusted signal strength (strength / ATR%)
	atr        float64
	reason     string
}

// findDailyBreakouts returns this close's long breakouts among coins not held
// and not already traded off this close, ranked by volatility-adjusted breakout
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
			found = append(found, dailyCandidate{symbol: sym, side: "long", closePrice: last, strength: strength, score: score, atr: atr,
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

// findDailyShortSignals scans cfg.ShortSymbols for Death-Cross short entries
// according to cfg.ShortEntryMode, filtering out coins whose trailing 24h
// funding rate is below cfg.ShortMaxNegDailyFunding.
func (at *AutoTrader) findDailyShortSignals(cfg store.DailyTrendConfig, dayClose, now time.Time, held map[string]bool,
	bars func(string) ([]market.Kline, error),
	fetchFunding func(symbol string, limit int) ([]market.FundingPoint, error),
	logf func(string, ...interface{})) []dailyCandidate {
	var found []dailyCandidate
	lastExit := at.lastExitBySymbol()
	closeMs := dayClose.UnixMilli()
	entryMode := shortEntryMode(cfg)
	shortBreakoutDays := cfg.ShortBreakoutDays
	if shortBreakoutDays <= 0 {
		shortBreakoutDays = 15
	}
	seen := make(map[string]bool, len(cfg.ShortSymbols))
	for _, rawSym := range cfg.ShortSymbols {
		sym := strings.ToUpper(strings.TrimSpace(rawSym))
		if sym == "" || seen[sym] {
			continue
		}
		seen[sym] = true
		if held[sym] || lastExit[sym] >= closeMs {
			continue // held (long or short), or already traded off this close
		}
		b, err := bars(sym)
		if err != nil {
			logf("%s: daily bars unavailable: %v", sym, err)
			continue
		}
		if len(b) == 0 || b[len(b)-1].CloseTime < closeMs-1 {
			continue // the bar for this close is not in yet
		}
		ok, strength, kind, detail := dailyShortSignal(b, entryMode, shortBreakoutDays, cfg.TrendEMADays)
		if !ok {
			continue
		}
		if cfg.ShortMaxNegDailyFunding < 0 && fetchFunding != nil {
			pts, ferr := fetchFunding(sym, dailyTrendFundingHistoryLimit)
			if ferr != nil {
				logf("%s: funding history unavailable (%v), skipping short this cycle", sym, ferr)
				continue
			}
			dailyFund, fundOK := trailingDailyFundingRate(pts, now)
			if !fundOK {
				logf("%s: trailing 24h funding unavailable, skipping short this cycle", sym)
				continue
			}
			if isShortFundingBlocked(dailyFund, cfg.ShortMaxNegDailyFunding) {
				logf("%s: short %s skipped, 24h funding %.4f%% < floor %.4f%%",
					sym, kind, dailyFund*100, cfg.ShortMaxNegDailyFunding*100)
				continue
			}
		}
		last := b[len(b)-1].Close
		atr := wilderATR(b, cfg.ATRDays)
		score := dailyBreakoutScore(strength, last, atr)
		found = append(found, dailyCandidate{
			symbol:     sym,
			side:       "short",
			closePrice: last,
			strength:   strength,
			score:      score,
			atr:        atr,
			reason:     fmt.Sprintf("short %s: %s (%.2f×ATR)", kind, detail, score),
		})
	}
	if len(found) == 0 {
		logf("no short signal (%s) at the %s close", entryMode, dayClose.Format("2006-01-02"))
	}
	// Rank short signals by raw breakdown/weakness depth (strength = 1 - close/low20
	// for breakdown) descending, tie-breaking by ATR-normalized score descending,
	// matching the V5 backtest specification.
	sort.Slice(found, func(i, j int) bool {
		if found[i].strength != found[j].strength {
			return found[i].strength > found[j].strength
		}
		return found[i].score > found[j].score
	})
	return found
}

// openDailyBreakouts fills free slots with the candidates, in order.
// Optional per-symbol weights (from AI weighted review) scale RiskPerTrade.
// baseRisk is the unthrottled config RiskPerTrade used to bound min-notional
// floor top-ups so small accounts are not locked out during bear throttling.
func (at *AutoTrader) openDailyBreakouts(ctx *kernel.Context, cfg store.DailyTrendConfig, baseRisk float64,
	slots int, minNotionals map[string]float64, weights map[string]float64, cands []dailyCandidate,
	logf func(string, ...interface{}), record *store.DecisionRecord) {
	if len(cands) == 0 {
		return
	}
	if slots < 0 {
		slots = 0
	}
	available := ctx.Account.AvailableBalance
	for _, c := range cands {
		side := normalizeDailyTrendSide(c.side)
		if slots <= 0 {
			logf("%s %s: signal skipped, no free position slots remaining", c.symbol, side)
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
		if at.openDailyTrendPosition(c.symbol, side, c.closePrice, c.atr, reason, symCfg, maxFloorRisk, minNotionals, ctx.Account.TotalEquity, &available, logf, record) {
			slots--
		}
	}
}

// dailyTrendTightStopATRMultiple returns the ATR multiple used when AI review
// tightens a trailing stop (capped at weightedTightStopATRMultiple = 2.0, or
// the configured base multiple when already tighter than 2.0).
func dailyTrendTightStopATRMultiple(cfg store.DailyTrendConfig, side string) float64 {
	base := dailyTrendATRMultipleForSide(cfg, side)
	if base > 0 && base < weightedTightStopATRMultiple {
		return base
	}
	return weightedTightStopATRMultiple
}

// applyReviewVerdicts acts on the AI's verdicts in enforce mode: rejected
// candidates (including cross-emitted "exit") are dropped, "exit" positions
// (long or short) are closed at market, and "tighten" (including defensively
// mapped "caution"/"reject") tightens the stop to 2xATR.
func (at *AutoTrader) applyReviewVerdicts(cands []dailyCandidate, positions []kernel.PositionInfo, verdicts map[string]reviewVerdict,
	bars func(string) ([]market.Kline, error), cfg store.DailyTrendConfig,
	logf func(string, ...interface{}), record *store.DecisionRecord) []dailyCandidate {
	kept := cands[:0]
	for _, c := range cands {
		v, ok := verdicts[c.symbol]
		if !ok {
			kept = append(kept, c)
			continue
		}
		side := normalizeDailyTrendSide(c.side)
		effective, mappedNote := normalizeCandidateVerdict(v.Action)
		if mappedNote != "" {
			logf("%s %s: WARNING AI enforce review %s (%d%%): %s", c.symbol, side, mappedNote, v.Confidence, v.Reasoning)
		}
		if effective == "reject" {
			logf("%s %s: signal dropped by the AI review (%s %d%%): %s", c.symbol, side, v.Action, v.Confidence, v.Reasoning)
			continue
		}
		kept = append(kept, c)
	}
	for _, p := range positions {
		side := strings.ToLower(strings.TrimSpace(p.Side))
		if side != "long" && side != "short" {
			continue
		}
		v, ok := verdicts[p.Symbol]
		if !ok {
			continue
		}
		effective, mappedNote := normalizePositionVerdict(v.Action)
		if mappedNote != "" {
			logf("%s %s: WARNING AI enforce review %s (%d%%): %s", p.Symbol, side, mappedNote, v.Confidence, v.Reasoning)
		}
		switch effective {
		case "exit":
			at.closeDailyTrendPosition(p, "AI review exit: "+v.Reasoning, logf, record)
		case "tighten":
			tightMult := dailyTrendTightStopATRMultiple(cfg, side)
			logf("%s %s: AI enforce review tightening stop to %.1f×ATR (%d%%): %s", p.Symbol, side, tightMult, v.Confidence, v.Reasoning)
			if bars != nil {
				at.updateDailyTrendStop(p, cfg, tightMult, "AI-tightened stop", bars, logf, record)
			} else {
				logf("%s %s: WARNING AI enforce review stop tighten skipped (no daily bars provider)", p.Symbol, side)
			}
		}
	}
	return kept
}

// applyWeightedReviewVerdicts applies graded sentiment/news weights in
// "weighted" mode: high-confidence rejects drop candidates, lower-confidence
// rejects or cautions halve size (0.5x), boosts raise size (1.25x), and open
// positions (long or short) either tighten stops (2xATR) or close on
// high-confidence exits. Cross-emitted or unrecognized verdicts are defensively
// mapped and explicitly logged so nothing fails silently.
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
		side := normalizeDailyTrendSide(c.side)
		w, drop, downgraded, mappedNote := weightedCandidateOutcome(v)
		if mappedNote != "" {
			logf("%s %s: WARNING AI weighted review %s (%d%%): %s",
				c.symbol, side, mappedNote, v.Confidence, v.Reasoning)
		}
		if drop {
			logf("%s %s: signal vetoed by AI weighted review (%s %d%%): %s",
				c.symbol, side, v.Action, v.Confidence, v.Reasoning)
			continue
		}
		if downgraded {
			logf("%s %s: AI %s (%d%% < %d%%) downgraded to %.2fx caution weight: %s",
				c.symbol, side, v.Action, v.Confidence, weightedRejectMinConfidence, w, v.Reasoning)
		} else if w != 1.0 {
			logf("%s %s: AI weighted review applied %.2fx weight (%s %d%%): %s",
				c.symbol, side, w, v.Action, v.Confidence, v.Reasoning)
		}
		weights[c.symbol] = w
		kept = append(kept, c)
	}
	for _, p := range positions {
		side := strings.ToLower(strings.TrimSpace(p.Side))
		if side != "long" && side != "short" {
			continue
		}
		v, ok := verdicts[p.Symbol]
		if !ok {
			continue
		}
		tightMult := dailyTrendTightStopATRMultiple(cfg, side)
		closeNow, tighten, downgraded, mappedNote := weightedPositionOutcome(v)
		if mappedNote != "" {
			logf("%s %s: WARNING AI weighted review %s (%d%%): %s",
				p.Symbol, side, mappedNote, v.Confidence, v.Reasoning)
		}
		switch {
		case closeNow:
			at.closeDailyTrendPosition(p, fmt.Sprintf("AI weighted exit (%d%%): %s", v.Confidence, v.Reasoning), logf, record)
		case tighten:
			if downgraded {
				logf("%s %s: AI exit (%d%% < %d%%) downgraded to %.1f×ATR stop tighten: %s",
					p.Symbol, side, v.Confidence, weightedExitMinConfidence, tightMult, v.Reasoning)
			} else {
				logf("%s %s: AI review tightening stop to %.1f×ATR (%d%%): %s", p.Symbol, side, tightMult, v.Confidence, v.Reasoning)
			}
			if bars != nil {
				at.updateDailyTrendStop(p, cfg, tightMult, "AI-tightened stop", bars, logf, record)
			} else {
				logf("%s %s: WARNING AI weighted review stop tighten skipped (no daily bars provider)", p.Symbol, side)
			}
		}
	}
	return kept, weights
}

func isExtremeGreedBlocked(maxFearGreed, currentValue int) bool {
	return maxFearGreed > 0 && currentValue >= maxFearGreed
}

func isExtremeFearShortBlocked(minFearGreed, currentValue int) bool {
	return minFearGreed > 0 && currentValue < minFearGreed
}

// isIntradayChaseTooFar blocks chasing a long breakout when live price has
// already surged more than dailyTrendMaxChaseATR (1.0 daily ATR) above the
// 00:00 UTC closing bar (e.g. FIGHTUSDT +28.2% / +2.72xATR after a 50m delay).
func isIntradayChaseTooFar(livePrice, dailyClose, atr float64) bool {
	return isIntradayChaseTooFarForSide("long", livePrice, dailyClose, atr)
}

// isIntradayChaseTooFarForSide blocks chasing a daily signal in either direction:
// for longs, surging >1.0×ATR above daily close; for shorts, plunging >1.0×ATR
// below daily close.
func isIntradayChaseTooFarForSide(side string, livePrice, dailyClose, atr float64) bool {
	if dailyClose <= 0 || atr <= 0 {
		return false
	}
	if normalizeDailyTrendSide(side) == "short" {
		return (dailyClose - livePrice) > dailyTrendMaxChaseATR*atr
	}
	return (livePrice - dailyClose) > dailyTrendMaxChaseATR*atr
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

func (at *AutoTrader) openDailyTrendPosition(symbol, side string, dailyClose, atr float64, reason string, cfg store.DailyTrendConfig,
	maxFloorRisk float64, minNotionals map[string]float64, equity float64, available *float64, logf func(string, ...interface{}), record *store.DecisionRecord) bool {
	side = normalizeDailyTrendSide(side)
	atrMult := dailyTrendATRMultipleForSide(cfg, side)

	price, err := at.trader.GetMarketPrice(symbol)
	if err != nil || price <= 0 || atr <= 0 {
		logf("%s %s: no price/ATR (price %.6f, atr %.6f, err %v), skipped", symbol, side, price, atr, err)
		return false
	}
	if isIntradayChaseTooFarForSide(side, price, dailyClose, atr) {
		if side == "short" {
			logf("%s short: price %.6f already %.1f%% (-%.2f×ATR) below daily close %.6f, skipping chase",
				symbol, price, 100*(price/dailyClose-1), (dailyClose-price)/atr, dailyClose)
		} else {
			logf("%s: price %.6f already +%.1f%% (+%.2f×ATR) above daily close %.6f, skipping chase",
				symbol, price, 100*(price/dailyClose-1), (price-dailyClose)/atr, dailyClose)
		}
		return false
	}

	var stop float64
	if side == "short" {
		stop = price + atrMult*atr
		if stop <= price {
			logf("%s short: stop %.6f must be above price %.6f, skipped", symbol, stop, price)
			return false
		}
	} else {
		stop = price - atrMult*atr
		if stop <= 0 || stop >= price {
			logf("%s: stop %.6f would be invalid (price %.6f), skipped", symbol, stop, price)
			return false
		}
	}

	minNotional := symbolDailyTrendMinNotional(symbol, minNotionals)
	floor := minNotional * dailyTrendMinNotionalHeadroom
	rawNotional := dailyTrendNotional(equity, cfg.RiskPerTrade, price, atr, atrMult)
	notional, ok := dailyTrendSizedNotionalWithCap(equity, cfg.RiskPerTrade, maxFloorRisk, price, atr, atrMult, minNotional)
	if !ok {
		logf("%s %s: signal skipped, %.2f USDT at %.1f%% risk is under the %.2f USDT floor and topping up would risk %.2f%% (cap %.1f%%)",
			symbol, side, rawNotional, 100*cfg.RiskPerTrade,
			floor, 100*floor*(atrMult*atr/price)/equity, 100*maxFloorRisk)
		return false
	}
	if rawNotional < floor {
		logf("%s %s: %.2f USDT at %.1f%% risk is under the exchange minimum, opening at %.2f USDT instead",
			symbol, side, rawNotional, 100*cfg.RiskPerTrade, notional)
	}
	if capped, wasCapped := at.enforcePositionValueRatio(notional, equity, symbol); wasCapped {
		notional = capped
	}
	leverage := at.dailyTrendLeverage(symbol)
	marginFactor := marginOverheadFactor/float64(leverage) + takerFeeRate
	affordable := *available / marginFactor * positionSizeSafetyFactor
	if notional > affordable {
		notional = affordable
		if notional < minNotional {
			logf("%s %s: only %.2f USDT margin available, under the %.0f USDT order minimum, skipped", symbol, side, notional, minNotional)
			return false
		}
	}
	quantity := notional / price
	if quantity*price < minNotional {
		// Fallback for floating-point edge before exchange step-size check.
		quantity = notional * dailyTrendMinNotionalHeadroom / price
	}
	// Guard against coarse exchange LOT_SIZE stepSize round-downs (e.g. BNBUSDT
	// step 0.01 = ~$4.42, AVAXUSDT step 1 = ~$5.58) where a 10.50 USDT floor
	// order rounds to nearest below the 10 USDT CheckMinNotional minimum.
	if fmtStr, ferr := at.trader.FormatQuantity(symbol, quantity); ferr == nil {
		if fmtQty, perr := strconv.ParseFloat(fmtStr, 64); perr == nil && fmtQty*price < minNotional*1.01 {
			step := decimalStepFromFormatted(fmtStr)
			steppedQty := math.Ceil((minNotional*1.01)/price/step) * step
			steppedNotional := steppedQty * price
			riskAtStepped := steppedNotional * (atrMult * atr / price) / equity
			_, valueCapped := at.enforcePositionValueRatio(steppedNotional, equity, symbol)
			if riskAtStepped <= maxFloorRisk && !valueCapped && steppedNotional <= affordable {
				logf("%s %s: step-size rounding (%s = %.2f USDT) near/below %.2f USDT min, stepping up to %.6g (%.2f USDT, risk %.2f%%)",
					symbol, side, fmtStr, fmtQty*price, minNotional, steppedQty, steppedNotional, 100*riskAtStepped)
				quantity = steppedQty
				notional = steppedNotional
			} else if fmtQty*price < minNotional {
				logf("%s %s: signal skipped, step-size rounding (%s = %.2f USDT) falls under %.2f USDT minimum and next step (%.2f USDT) exceeds cap (risk %.2f%% vs %.1f%%)",
					symbol, side, fmtStr, fmtQty*price, minNotional, steppedNotional, 100*riskAtStepped, 100*maxFloorRisk)
				return false
			}
		}
	}

	actionName := "open_long"
	posSide := "LONG"
	if side == "short" {
		actionName = "open_short"
		posSide = "SHORT"
	}
	action := store.DecisionAction{Action: actionName, Symbol: symbol, Quantity: quantity, Leverage: leverage, Price: price,
		StopLoss: stop, Reasoning: "daily trend: " + reason, Timestamp: time.Now().UTC()}
	defer func() { record.Decisions = append(record.Decisions, action) }()

	if err := at.trader.SetMarginMode(symbol, at.config.IsCrossMargin); err != nil {
		logf("%s %s: set margin mode failed (%v), continuing", symbol, side, err)
	}

	var order map[string]interface{}
	if side == "short" {
		order, err = at.trader.OpenShort(symbol, quantity, leverage)
	} else {
		order, err = at.trader.OpenLong(symbol, quantity, leverage)
	}
	if err != nil {
		logf("%s %s: open failed: %v", symbol, side, err)
		action.Error = err.Error()
		return false
	}
	if orderID, ok := order["orderId"].(int64); ok {
		action.OrderID = orderID
	}
	at.recordAndConfirmOrder(order, symbol, actionName, quantity, price, leverage, 0)
	if at.positionFirstSeenTime != nil {
		at.positionFirstSeenTime[symbol+"_"+side] = time.Now().UnixMilli()
	}

	if err := at.trader.SetStopLoss(symbol, posSide, quantity, stop); err != nil {
		// Never hold a position this mode cannot protect. Close using the exact
		// opened quantity directly (not 0) because Binance FuturesTrader caches
		// GetPositions() for 15s and CloseShort(sym, 0)/CloseLong(sym, 0) would
		// see a stale empty position and fail to roll back.
		logf("%s %s: stop placement failed (%v), closing instead of holding it unprotected", symbol, side, err)
		var cerr error
		if side == "short" {
			_, cerr = at.trader.CloseShort(symbol, quantity)
		} else {
			_, cerr = at.trader.CloseLong(symbol, quantity)
		}
		if cerr != nil {
			logf("%s %s: emergency rollback close also failed: %v", symbol, side, cerr)
		}
		action.Error = "stop placement failed: " + err.Error()
		return false
	}
	*available -= notional * marginFactor
	action.Success = true
	if side == "short" {
		logf("%s: opened short %.6f @ ~%.6f (%.2f USDT, %dx), stop %.6f (%.1f×ATR %.6f, %.1f%% above); %s",
			symbol, quantity, price, notional, leverage, stop, atrMult, atr, 100*(stop-price)/price, reason)
	} else {
		logf("%s: opened long %.6f @ ~%.6f (%.2f USDT, %dx), stop %.6f (%.1f×ATR %.6f, %.1f%% below); %s",
			symbol, quantity, price, notional, leverage, stop, atrMult, atr, 100*(price-stop)/price, reason)
	}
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

// dailyShortPullback reports whether the last closed bar shows a failed bounce
// in an established downtrend: close < EMA(emaDays), EMA20 < EMA(emaDays),
// intraday high > EMA10, and a red close (close < open).
func dailyShortPullback(bars []market.Kline, emaDays int) (bool, float64, string) {
	n := len(bars)
	minBars := emaDays
	if dailyTrendShortEMAMid > minBars {
		minBars = dailyTrendShortEMAMid
	}
	if n < minBars || n < 2 {
		return false, 0, ""
	}
	closes := make([]float64, n)
	for i, k := range bars {
		closes[i] = k.Close
	}
	last := bars[n-1]
	ema10 := emaLast(closes, dailyTrendShortEMAFast)
	ema20 := emaLast(closes, dailyTrendShortEMAMid)
	emaTrend := emaLast(closes, emaDays)
	if last.Close <= 0 || emaTrend <= 0 {
		return false, 0, ""
	}
	if last.Close < emaTrend && ema20 < emaTrend && last.High > ema10 && last.Close < last.Open {
		strength := (emaTrend - last.Close) / emaTrend
		detail := fmt.Sprintf("close %.6f < open %.6f & EMA%d %.6f (EMA20 %.6f < EMA%d, high %.6f > EMA10 %.6f)",
			last.Close, last.Open, emaDays, emaTrend, ema20, emaDays, last.High, ema10)
		return true, strength, detail
	}
	return false, 0, ""
}

// dailyShortBreakdown reports whether the last closed bar broke below every
// close of the prior breakoutDays while trading below EMA(emaDays).
func dailyShortBreakdown(closes []float64, breakoutDays, emaDays int) (bool, float64, float64) {
	n := len(closes)
	if n < breakoutDays+1 || n < emaDays {
		return false, 0, 0
	}
	last := closes[n-1]
	low := closes[n-1-breakoutDays]
	for _, c := range closes[n-breakoutDays : n-1] {
		low = math.Min(low, c)
	}
	if low <= 0 || last >= low || last >= emaLast(closes, emaDays) {
		return false, 0, 0
	}
	return true, 1 - last/low, low
}

// dailyShortSignal evaluates the configured short entry mode ("pullback",
// "breakdown", or "hybrid") on closed daily bars.
func dailyShortSignal(bars []market.Kline, mode string, breakoutDays, emaDays int) (ok bool, strength float64, kind string, detail string) {
	closes := make([]float64, len(bars))
	for i, b := range bars {
		closes[i] = b.Close
	}
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "pullback":
		if pbOK, pbStr, pbDetail := dailyShortPullback(bars, emaDays); pbOK {
			return true, pbStr, "pullback", pbDetail
		}
		return false, 0, "", ""
	case "hybrid":
		pbOK, pbStr, pbDetail := dailyShortPullback(bars, emaDays)
		bdOK, bdStr, priorLow := dailyShortBreakdown(closes, breakoutDays, emaDays)
		switch {
		case pbOK && bdOK:
			last := closes[len(closes)-1]
			str := math.Max(pbStr, bdStr)
			return true, str, "pullback+breakdown", fmt.Sprintf("close %.6f < %d-day low %.6f (-%.2f%%) & pullback rejection",
				last, breakoutDays, priorLow, 100*bdStr)
		case pbOK:
			return true, pbStr, "pullback", pbDetail
		case bdOK:
			last := closes[len(closes)-1]
			return true, bdStr, "breakdown", fmt.Sprintf("close %.6f < %d-day low %.6f (-%.2f%%) and below EMA%d",
				last, breakoutDays, priorLow, 100*bdStr, emaDays)
		default:
			return false, 0, "", ""
		}
	default: // "breakdown" (V5 locked default)
		if bdOK, bdStr, priorLow := dailyShortBreakdown(closes, breakoutDays, emaDays); bdOK {
			last := closes[len(closes)-1]
			return true, bdStr, "breakdown", fmt.Sprintf("close %.6f < %d-day low %.6f (-%.2f%%) and below EMA%d",
				last, breakoutDays, priorLow, 100*bdStr, emaDays)
		}
		return false, 0, "", ""
	}
}

// trailingDailyFundingRate sums all funding settlements within the trailing
// 24h window ending at the latest print (3 prints for 8h, 6 for 4h, 24 for 1h).
// Returns ok=false if no prints exist or the latest print is older than 24h.
func trailingDailyFundingRate(points []market.FundingPoint, now time.Time) (float64, bool) {
	if len(points) == 0 {
		return 0, false
	}
	latest := points[len(points)-1].Time
	for _, p := range points {
		if p.Time > latest {
			latest = p.Time
		}
	}
	const dayMs = int64(24 * 60 * 60 * 1000)
	if !now.IsZero() && now.UnixMilli()-latest > dayMs {
		return 0, false
	}
	// 23h59m cutoff avoids ±few-second exchange timestamp jitter double-counting
	// the settlement exactly 24h prior while keeping all 8h/4h/1h prints.
	cutoff := latest - dayMs + 60_000
	sum := 0.0
	count := 0
	for _, p := range points {
		if p.Time > cutoff && p.Time <= latest {
			sum += p.Rate
			count++
		}
	}
	if count == 0 {
		return 0, false
	}
	return sum, true
}

// isShortFundingBlocked reports whether a coin's trailing 24h daily funding is
// more negative than the configured ceiling (e.g. -0.0002 = -0.02%/day).
func isShortFundingBlocked(dailyFunding, maxNegDailyFunding float64) bool {
	if maxNegDailyFunding >= 0 {
		return false
	}
	return dailyFunding < maxNegDailyFunding
}

// emaLast is the final value of an EMA seeded with the first close.
func emaLast(closes []float64, period int) float64 {
	if len(closes) == 0 {
		return 0
	}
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

// chandelierStop is the best (highest) of the entry price and every daily close
// since entry, minus mult ATRs (for long positions).
func chandelierStop(bars []market.Kline, entryMs int64, entryPrice, atr, mult float64) float64 {
	return chandelierStopForSide("long", bars, entryMs, entryPrice, atr, mult)
}

// chandelierStopForSide computes the trailing chandelier stop for either side:
//   - "long": highest daily close since entry minus mult*atr
//   - "short": lowest daily close since entry plus mult*atr
func chandelierStopForSide(side string, bars []market.Kline, entryMs int64, entryPrice, atr, mult float64) float64 {
	if normalizeDailyTrendSide(side) == "short" {
		bestLow := entryPrice
		for _, b := range bars {
			if b.CloseTime > entryMs && b.Close > 0 && (bestLow <= 0 || b.Close < bestLow) {
				bestLow = b.Close
			}
		}
		return bestLow + mult*atr
	}
	bestHigh := entryPrice
	for _, b := range bars {
		if b.CloseTime > entryMs && b.Close > bestHigh {
			bestHigh = b.Close
		}
	}
	return bestHigh - mult*atr
}

// chandelierStopWithBreakeven computes the trailing chandelier stop for either
// side and, when breakevenR > 0 and a closed daily bar since entry has reached
// at least breakevenR * (baseATRMult * entryATR) in the trade's favor, locks
// the stop at or beyond breakeven (entry ± dailyTrendBreakevenFeeBuffer).
// Stateless: derives entryATR from closed bars with CloseTime <= entryMs; if
// entryMs is missing or fewer than atrDays+1 pre-entry bars exist, safely falls
// back to the standard chandelier stop.
func chandelierStopWithBreakeven(side string, bars []market.Kline, entryMs int64, entryPrice, atr, mult float64,
	atrDays int, baseATRMult, breakevenR float64) (candidate float64, breakevenApplied bool) {
	candidate = chandelierStopForSide(side, bars, entryMs, entryPrice, atr, mult)
	if breakevenR <= 0 || baseATRMult <= 0 || entryPrice <= 0 || entryMs <= 0 || atrDays <= 0 {
		return candidate, false
	}
	var preEntry []market.Kline
	for _, b := range bars {
		if b.CloseTime <= entryMs {
			preEntry = append(preEntry, b)
		}
	}
	entryATR := wilderATR(preEntry, atrDays)
	if entryATR <= 0 {
		return candidate, false
	}
	oneR := baseATRMult * entryATR
	if normalizeDailyTrendSide(side) == "short" {
		bestLow := 0.0
		for _, b := range bars {
			if b.CloseTime > entryMs && b.Close > 0 && (bestLow == 0 || b.Close < bestLow) {
				bestLow = b.Close
			}
		}
		if bestLow > 0 && bestLow <= entryPrice-breakevenR*oneR {
			beStop := entryPrice * (1 - dailyTrendBreakevenFeeBuffer)
			if beStop > 0 && (candidate <= 0 || beStop < candidate) {
				return beStop, true
			}
		}
		return candidate, false
	}
	bestHigh := 0.0
	for _, b := range bars {
		if b.CloseTime > entryMs && b.Close > bestHigh {
			bestHigh = b.Close
		}
	}
	if bestHigh > 0 && bestHigh >= entryPrice+breakevenR*oneR {
		beStop := entryPrice * (1 + dailyTrendBreakevenFeeBuffer)
		if beStop > candidate {
			return beStop, true
		}
	}
	return candidate, false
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

// dailyTrendNotional sizes a position so that a stop mult ATRs from price
// costs riskFraction of equity.
func dailyTrendNotional(equity, riskFraction, price, atr, mult float64) float64 {
	if price <= 0 || atr <= 0 || mult <= 0 {
		return 0
	}
	return equity * riskFraction / (mult * atr / price)
}

// decimalStepFromFormatted infers the exchange quantity step (10^-precision)
// from a FormatQuantity string (e.g. "0.02" -> 0.01, "2" -> 1, "0.014" -> 0.001).
func decimalStepFromFormatted(formatted string) float64 {
	s := strings.TrimSpace(formatted)
	dot := strings.IndexByte(s, '.')
	if dot < 0 {
		return 1.0
	}
	return math.Pow10(-(len(s) - dot - 1))
}

// shouldRaiseDailyStop reports whether a long resting stop should be replaced
// with candidate.
func shouldRaiseDailyStop(current, candidate float64, found bool) bool {
	return shouldTightenDailyStop("long", current, candidate, found)
}

// shouldTightenDailyStop reports whether a resting stop should be replaced with
// candidate for either long or short positions. An unprotected position (!found)
// always places a valid positive stop; an existing stop only moves strictly in
// the position's favor (higher for long, lower for short) by at least
// dailyTrendStopRaiseMinStep (0.1%) to prevent exchange tick-rounding churn.
func shouldTightenDailyStop(side string, current, candidate float64, found bool) bool {
	if candidate <= 0 {
		return false
	}
	if !found {
		return true
	}
	if normalizeDailyTrendSide(side) == "short" {
		return candidate < current*(1-dailyTrendStopRaiseMinStep)
	}
	return candidate > current*(1+dailyTrendStopRaiseMinStep)
}

// dailyBreakoutScore measures signal strength in units of daily ATR
// (strength / ATR%), favouring clean trend moves over noisy high-ATR spikes.
func dailyBreakoutScore(strength, closePrice, atr float64) float64 {
	if closePrice > 0 && atr > 0 {
		return strength / (atr / closePrice)
	}
	return strength
}

func normalizeDailyTrendSide(side string) string {
	if strings.ToLower(strings.TrimSpace(side)) == "short" {
		return "short"
	}
	return "long"
}

func dailyTrendATRMultipleForSide(cfg store.DailyTrendConfig, side string) float64 {
	if normalizeDailyTrendSide(side) == "short" && cfg.ShortATRMultiple > 0 {
		return cfg.ShortATRMultiple
	}
	return cfg.ATRMultiple
}

func shortEntryMode(cfg store.DailyTrendConfig) string {
	switch strings.ToLower(strings.TrimSpace(cfg.ShortEntryMode)) {
	case "pullback":
		return "pullback"
	case "hybrid":
		return "hybrid"
	default:
		return "breakdown"
	}
}

func shortEntrySlots(cfg store.DailyTrendConfig, totalOpen, openShorts int) int {
	shortCap := cfg.ShortMaxPositions - openShorts
	totalCap := cfg.MaxPositions - totalOpen
	slots := shortCap
	if totalCap < slots {
		slots = totalCap
	}
	if slots < 0 {
		return 0
	}
	return slots
}

func bearRegimeMode(cfg store.DailyTrendConfig) string {
	switch strings.ToLower(strings.TrimSpace(cfg.BearRegime)) {
	case "half":
		return "half"
	case "pause":
		return "pause"
	case "short_majors":
		return "short_majors"
	default:
		return "off"
	}
}

// isBTCBullFlip reports whether BTC's latest closed daily bar is strictly above
// its TrendEMADays EMA, used to immediately close open daily-trend shorts.
func isBTCBullFlip(btcBars []market.Kline, fastEMADays int) (bool, float64, float64) {
	if fastEMADays <= 0 || len(btcBars) < fastEMADays {
		return false, 0, 0
	}
	closes := make([]float64, len(btcBars))
	for i, b := range btcBars {
		closes[i] = b.Close
	}
	last := closes[len(closes)-1]
	emaFast := emaLast(closes, fastEMADays)
	return last > emaFast, last, emaFast
}

// classifyDailyTrendRegime classifies BTC's closed daily bars into one of the
// three V5 macro regimes:
//   - Bull: BTC close > EMA50
//   - Shallow Pullback: BTC close <= EMA50 && EMA50 >= EMA200
//   - Structural Death Cross: BTC close < EMA50 && EMA50 < EMA200
func classifyDailyTrendRegime(btcBars []market.Kline, fastEMADays int) (regime dailyTrendRegime, last, emaFast, ema200 float64, ok bool) {
	if fastEMADays <= 0 || len(btcBars) < dailyTrendLongEMADays || len(btcBars) < fastEMADays {
		return regimeUnknown, 0, 0, 0, false
	}
	closes := make([]float64, len(btcBars))
	for i, b := range btcBars {
		closes[i] = b.Close
	}
	last = closes[len(closes)-1]
	emaFast = emaLast(closes, fastEMADays)
	ema200 = emaLast(closes, dailyTrendLongEMADays)
	if last > emaFast {
		return regimeBull, last, emaFast, ema200, true
	}
	if last < emaFast && emaFast < ema200 {
		return regimeDeathCross, last, emaFast, ema200, true
	}
	return regimeShallowPullback, last, emaFast, ema200, true
}

// effectiveDailyTrendLimits applies cfg.BearRegime when BTC's latest closed
// daily bar sits at or below its TrendEMADays EMA.
func effectiveDailyTrendLimits(cfg store.DailyTrendConfig, btcBars []market.Kline) (maxPos int, risk float64, paused bool, note string) {
	maxPos, risk = cfg.MaxPositions, cfg.RiskPerTrade
	mode := bearRegimeMode(cfg)
	if mode == "off" {
		return maxPos, risk, false, ""
	}
	if mode == "short_majors" {
		regime, last, emaFast, ema200, ok := classifyDailyTrendRegime(btcBars, cfg.TrendEMADays)
		if !ok {
			return 0, 0, true, fmt.Sprintf("BTC daily bars insufficient for EMA%d (%d < %d): new entries paused",
				dailyTrendLongEMADays, len(btcBars), dailyTrendLongEMADays)
		}
		switch regime {
		case regimeBull:
			return maxPos, risk, false, ""
		case regimeShallowPullback:
			return 0, 0, true, fmt.Sprintf("BTC shallow pullback (close %.1f <= EMA%d %.1f, EMA%d >= EMA%d %.1f): new entries paused",
				last, cfg.TrendEMADays, emaFast, cfg.TrendEMADays, dailyTrendLongEMADays, ema200)
		case regimeDeathCross:
			return 0, 0, true, fmt.Sprintf("BTC death-cross bear regime (close %.1f < EMA%d %.1f < EMA%d %.1f): long entries disabled, short_majors active",
				last, cfg.TrendEMADays, emaFast, dailyTrendLongEMADays, ema200)
		}
	}
	if len(btcBars) < cfg.TrendEMADays {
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

func resolveDailyTrendMinNotionals(cfg store.DailyTrendConfig, logf func(string, ...interface{})) map[string]float64 {
	limit := cfg.TopVolumeLimit
	if limit < 50 {
		limit = 50
	}
	perps, err := market.FetchBinanceLiquidPerps(limit)
	if err != nil || len(perps) == 0 {
		logf("dynamic minNotionals unavailable (%v), using static defaults", err)
		return nil
	}
	minNotionals := make(map[string]float64, len(perps))
	for _, p := range perps {
		if p.MinNotional > 0 {
			minNotionals[p.Symbol] = p.MinNotional
		}
	}
	return minNotionals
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
