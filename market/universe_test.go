package market

import "testing"

func TestRankBinanceLiquidPerpsFiltersAndSorts(t *testing.T) {
	symbols := []binanceExchangeSymbol{
		{
			Symbol: "BTCUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "BTC", Status: "TRADING",
			Filters: []binanceSymbolFilter{{FilterType: "MIN_NOTIONAL", Notional: "50"}},
		},
		{
			Symbol: "ETHUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "ETH", Status: "TRADING",
			Filters: []binanceSymbolFilter{{FilterType: "MIN_NOTIONAL", Notional: "20"}},
		},
		{
			Symbol: "SOLUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "SOL", Status: "TRADING",
			Filters: []binanceSymbolFilter{{FilterType: "MIN_NOTIONAL", Notional: "5"}},
		},
		// Must be excluded: stablecoin, commodity, non-perpetual, non-trading, non-USDT
		{Symbol: "USDCUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "USDC", Status: "TRADING"},
		{Symbol: "PAXGUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "PAXG", Status: "TRADING"},
		{Symbol: "BTCDOMUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "BTCDOM", Status: "TRADING"},
		{Symbol: "BTCUSDT_261225", ContractType: "CURRENT_QUARTER", QuoteAsset: "USDT", BaseAsset: "BTC", Status: "TRADING"},
		{Symbol: "DEADUSDT", ContractType: "PERPETUAL", QuoteAsset: "USDT", BaseAsset: "DEAD", Status: "SETTLING"},
		{Symbol: "BTCUSDC", ContractType: "PERPETUAL", QuoteAsset: "USDC", BaseAsset: "BTC", Status: "TRADING"},
	}
	tickers := []binanceTicker24h{
		{Symbol: "BTCUSDT", QuoteVolume: "5000000000"},
		{Symbol: "ETHUSDT", QuoteVolume: "2000000000"},
		{Symbol: "SOLUSDT", QuoteVolume: "3000000000"},
		{Symbol: "USDCUSDT", QuoteVolume: "9999999999"},
	}

	got := rankBinanceLiquidPerps(symbols, tickers)
	if len(got) != 3 {
		t.Fatalf("got %d symbols (%+v), want 3", len(got), got)
	}
	if got[0].Symbol != "BTCUSDT" || got[0].MinNotional != 50 {
		t.Fatalf("rank 0 = %+v, want BTCUSDT minNotional=50", got[0])
	}
	if got[1].Symbol != "SOLUSDT" || got[1].MinNotional != 5 {
		t.Fatalf("rank 1 = %+v, want SOLUSDT minNotional=5", got[1])
	}
	if got[2].Symbol != "ETHUSDT" || got[2].MinNotional != 20 {
		t.Fatalf("rank 2 = %+v, want ETHUSDT minNotional=20", got[2])
	}
}
