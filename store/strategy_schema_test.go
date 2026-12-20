package store

import (
	"encoding/json"
	"testing"
)

func TestStrategyConfigMarshalSeparatesGridAndAIConfig(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	cfg.StrategyType = "grid_trading"
	cfg.GridConfig = &GridStrategyConfig{
		Symbol:          "BTCUSDT",
		GridCount:       20,
		TotalInvestment: 200,
		Leverage:        2,
		UseATRBounds:    true,
		ATRMultiplier:   2,
		Distribution:    "uniform",
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal grid config: %v", err)
	}

	var asMap map[string]any
	if err := json.Unmarshal(raw, &asMap); err != nil {
		t.Fatalf("unmarshal grid config map: %v", err)
	}
	if asMap["strategy_type"] != "grid_trading" {
		t.Fatalf("expected grid strategy_type, got %v", asMap["strategy_type"])
	}
	if _, ok := asMap["grid_config"]; !ok {
		t.Fatalf("expected grid_config in grid strategy JSON: %s", string(raw))
	}
	for _, key := range []string{"ai_config", "coin_source", "indicators", "risk_control", "prompt_sections", "custom_prompt"} {
		if _, ok := asMap[key]; ok {
			t.Fatalf("did not expect %s in grid strategy JSON: %s", key, string(raw))
		}
	}
}

func TestStrategyConfigUnmarshalLegacyFlatAIConfig(t *testing.T) {
	raw := []byte(`{
		"strategy_type":"ai_trading",
		"coin_source":{"source_type":"static","static_coins":["ETHUSDT"]},
		"indicators":{"klines":{"primary_timeframe":"15m"}},
		"risk_control":{"max_positions":2,"min_confidence":80},
		"prompt_sections":{"entry_standards":"trend only"},
		"custom_prompt":"prefer ETH"
	}`)

	var cfg StrategyConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal legacy flat config: %v", err)
	}
	if cfg.CoinSource.SourceType != "static" || len(cfg.CoinSource.StaticCoins) != 1 || cfg.CoinSource.StaticCoins[0] != "ETHUSDT" {
		t.Fatalf("legacy coin source was not normalized: %+v", cfg.CoinSource)
	}
	if cfg.Indicators.Klines.PrimaryTimeframe != "15m" {
		t.Fatalf("legacy indicators were not normalized: %+v", cfg.Indicators.Klines)
	}

	normalized, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal normalized config: %v", err)
	}
	var asMap map[string]any
	if err := json.Unmarshal(normalized, &asMap); err != nil {
		t.Fatalf("unmarshal normalized map: %v", err)
	}
	if _, ok := asMap["ai_config"]; !ok {
		t.Fatalf("expected ai_config after normalizing legacy config: %s", string(normalized))
	}
	if _, ok := asMap["coin_source"]; ok {
		t.Fatalf("did not expect legacy coin_source at top level: %s", string(normalized))
	}
}

func TestStrategyConfigNormalizeProductSchemaForLLMLabels(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	patch := map[string]any{
		"strategy_type": "AI strategy",
		"ai_config": map[string]any{
			"coin_source": map[string]any{
				"source_type": "AI500",
			},
			"indicators": map[string]any{
				"klines": map[string]any{
					"primary_timeframe":   "1 minute",
					"selected_timeframes": []any{`["1m"`, `"5m"`, `"15m"]`},
				},
			},
		},
	}

	merged, err := MergeStrategyConfig(cfg, patch)
	if err != nil {
		t.Fatalf("merge strategy config: %v", err)
	}
	merged.ClampLimits()

	if merged.StrategyType != "ai_trading" {
		t.Fatalf("strategy_type = %q, want ai_trading", merged.StrategyType)
	}
	if merged.CoinSource.SourceType != "ai500" {
		t.Fatalf("source_type = %q, want ai500", merged.CoinSource.SourceType)
	}
	if !merged.CoinSource.UseAI500 || merged.CoinSource.UseOITop || merged.CoinSource.UseOILow {
		t.Fatalf("coin source flags not normalized: %+v", merged.CoinSource)
	}
	if merged.Indicators.Klines.PrimaryTimeframe != "1m" {
		t.Fatalf("primary_timeframe = %q, want 1m", merged.Indicators.Klines.PrimaryTimeframe)
	}
	want := []string{"1m", "5m", "15m"}
	if len(merged.Indicators.Klines.SelectedTimeframes) != len(want) {
		t.Fatalf("selected_timeframes = %+v, want %+v", merged.Indicators.Klines.SelectedTimeframes, want)
	}
	for i := range want {
		if merged.Indicators.Klines.SelectedTimeframes[i] != want[i] {
			t.Fatalf("selected_timeframes = %+v, want %+v", merged.Indicators.Klines.SelectedTimeframes, want)
		}
	}
}

func TestStrategyConfigNormalizeProductSchemaForVergexSignal(t *testing.T) {
	cfg := GetDefaultStrategyConfig("zh")
	cfg.CoinSource = CoinSourceConfig{
		SourceType: "Claw402 Vergex signal board",
	}

	cfg.NormalizeProductSchema()

	if cfg.CoinSource.SourceType != "vergex_signal" {
		t.Fatalf("source_type = %q, want vergex_signal", cfg.CoinSource.SourceType)
	}
	if cfg.CoinSource.VergexLimit != 10 {
		t.Fatalf("vergex_limit = %d, want 10", cfg.CoinSource.VergexLimit)
	}
	if cfg.CoinSource.VergexMarketType != "all" {
		t.Fatalf("vergex_market_type = %q, want all", cfg.CoinSource.VergexMarketType)
	}
	if cfg.CoinSource.VergexChain != "hyperliquid" {
		t.Fatalf("vergex_chain = %q, want hyperliquid", cfg.CoinSource.VergexChain)
	}
}

func TestStrategyConfigNormalizeProductSchemaForVergexSignalLimits(t *testing.T) {
	t.Run("dynamic board keeps the one built-in strategy candidate depth", func(t *testing.T) {
		cfg := GetDefaultStrategyConfig("zh")
		cfg.CoinSource = CoinSourceConfig{
			SourceType:    "vergex_signal",
			VergexLimit:   1,
			StaticCoins:   nil,
			VergexChain:   "hyperliquid",
			VergexLiqBand: "",
		}

		cfg.NormalizeProductSchema()

		if cfg.CoinSource.VergexLimit != 10 {
			t.Fatalf("vergex_limit = %d, want 10", cfg.CoinSource.VergexLimit)
		}
	})

	t.Run("manual picks keep selected count", func(t *testing.T) {
		cfg := GetDefaultStrategyConfig("zh")
		cfg.CoinSource = CoinSourceConfig{
			SourceType:  "vergex_signal",
			VergexLimit: 1,
			StaticCoins: []string{"xyz:nvda", "XYZ:AAPL"},
		}

		cfg.NormalizeProductSchema()

		if cfg.CoinSource.VergexLimit != 2 {
			t.Fatalf("vergex_limit = %d, want 2", cfg.CoinSource.VergexLimit)
		}
		if got := cfg.CoinSource.StaticCoins; len(got) != 2 || got[0] != "XYZ:NVDA" || got[1] != "XYZ:AAPL" {
			t.Fatalf("static_coins = %+v, want normalized xyz symbols", got)
		}
	})
}

// The live strategy row is stored in the old flat layout; the daily trend
// block must survive both that and a save in the nested ai_config layout.
func TestDailyTrendConfigRoundTripsBothLayouts(t *testing.T) {
	flat := []byte(`{"risk_control":{"max_positions":3,"daily_trend":{"enabled":true,"risk_per_trade":0.02,"max_positions":5,"top_volume_limit":80,"bear_regime":"half","max_entry_fear_greed":75,"ai_review":"weighted","symbols":["ZECUSDT"]}}}`)
	var cfg StrategyConfig
	if err := json.Unmarshal(flat, &cfg); err != nil {
		t.Fatalf("unmarshal flat layout: %v", err)
	}
	dt := cfg.RiskControl.DailyTrend
	if dt == nil || !dt.Enabled || dt.RiskPerTrade != 0.02 || dt.MaxPositions != 5 || dt.TopVolumeLimit != 80 || dt.BearRegime != "half" || dt.MaxEntryFearGreed != 75 || dt.AIReview != "weighted" || len(dt.Symbols) != 1 {
		t.Fatalf("flat layout lost the daily trend block: %+v", dt)
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var back StrategyConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal nested layout: %v", err)
	}
	if got := back.RiskControl.DailyTrend; got == nil || !got.Enabled || got.RiskPerTrade != 0.02 || got.MaxPositions != 5 || got.TopVolumeLimit != 80 || got.BearRegime != "half" || got.MaxEntryFearGreed != 75 || got.AIReview != "weighted" || got.Symbols[0] != "ZECUSDT" {
		t.Fatalf("nested layout lost the daily trend block: %s", raw)
	}
}

func TestDailyTrendV5ConfigRoundTripsAndDefaults(t *testing.T) {
	flat := []byte(`{"risk_control":{"max_positions":5,"disable_shorts":false,"daily_trend":{"enabled":true,"bear_regime":"short_majors","short_entry_mode":"hybrid","short_breakout_days":12,"short_symbols":["ETHUSDT","SOLUSDT"],"short_max_positions":2,"short_atr_multiple":3.0,"short_min_fear_greed":12,"short_max_neg_daily_funding":-0.0003,"breakeven_r":1.5}}}`)
	var cfg StrategyConfig
	if err := json.Unmarshal(flat, &cfg); err != nil {
		t.Fatalf("unmarshal v5 flat: %v", err)
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal v5 nested: %v", err)
	}
	var back StrategyConfig
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("unmarshal v5 nested: %v", err)
	}
	got := back.RiskControl.DailyTrend
	if got == nil || got.BearRegime != "short_majors" || got.ShortEntryMode != "hybrid" ||
		got.ShortBreakoutDays != 12 ||
		len(got.ShortSymbols) != 2 || got.ShortSymbols[0] != "ETHUSDT" ||
		got.ShortMaxPositions != 2 || got.ShortATRMultiple != 3.0 ||
		got.ShortMinFearGreed != 12 || got.ShortMaxNegDailyFunding != -0.0003 ||
		got.BreakevenR != 1.5 {
		t.Fatalf("v5 fields did not round-trip: %+v", got)
	}

	def := (DailyTrendConfig{Enabled: true, BearRegime: "short_majors"}).WithDefaults()
	if def.BreakoutDays != 20 || def.ShortEntryMode != "breakdown" || def.ShortBreakoutDays != 15 ||
		len(def.ShortSymbols) != 10 || def.ShortMaxPositions != 3 || def.ShortATRMultiple != 2.5 ||
		def.ShortMinFearGreed != 10 || def.ShortMaxNegDailyFunding != -0.0002 || def.BreakevenR != 1.0 {
		t.Fatalf("unexpected v5 defaults: %+v", def)
	}

	disabledBE := (DailyTrendConfig{Enabled: true, BreakevenR: -1}).WithDefaults()
	if disabledBE.BreakevenR != -1 {
		t.Fatalf("negative BreakevenR must stay disabled (-1), got %v", disabledBE.BreakevenR)
	}
}
