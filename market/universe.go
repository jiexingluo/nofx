package market

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// LiquidPerp describes one active Binance USDT-M perpetual ranked by 24h quote
// volume, together with its exchange MIN_NOTIONAL filter.
type LiquidPerp struct {
	Symbol         string
	QuoteVolume24h float64
	MinNotional    float64
}

// excludedUniverseAssets skips stablecoins, commodities and composite indices
// that are not directional crypto trends.
var excludedUniverseAssets = map[string]bool{
	"USDC": true, "FDUSD": true, "BUSD": true, "TUSD": true, "USDP": true,
	"DAI": true, "USDE": true, "USDD": true, "EUR": true,
	"PAXG": true, "XAU": true, "XAG": true,
	"BTCDOM": true, "DEFI": true, "ALL": true, "BLUEBIRD": true, "FOOTBALL": true,
}

const liquidPerpsCacheTTL = 6 * time.Hour

var (
	liquidPerpsMu     sync.Mutex
	liquidPerpsCached []LiquidPerp
	liquidPerpsAt     time.Time
)

type binanceExchangeInfoResp struct {
	Symbols []binanceExchangeSymbol `json:"symbols"`
}

type binanceExchangeSymbol struct {
	Symbol       string                `json:"symbol"`
	ContractType string                `json:"contractType"`
	QuoteAsset   string                `json:"quoteAsset"`
	BaseAsset    string                `json:"baseAsset"`
	Status       string                `json:"status"`
	Filters      []binanceSymbolFilter `json:"filters"`
}

type binanceSymbolFilter struct {
	FilterType string `json:"filterType"`
	Notional   string `json:"notional"`
}

type binanceTicker24h struct {
	Symbol      string `json:"symbol"`
	QuoteVolume string `json:"quoteVolume"`
}

// FetchBinanceLiquidPerps returns up to limit active Binance USDT-M perpetuals
// sorted by 24h USDT quote volume descending (excluding stablecoins, gold and
// index contracts). Results are cached in memory for 6 hours.
func FetchBinanceLiquidPerps(limit int) ([]LiquidPerp, error) {
	if limit <= 0 {
		return nil, nil
	}
	liquidPerpsMu.Lock()
	if len(liquidPerpsCached) > 0 && time.Since(liquidPerpsAt) < liquidPerpsCacheTTL {
		out := sliceLiquidPerps(liquidPerpsCached, limit)
		liquidPerpsMu.Unlock()
		return out, nil
	}
	liquidPerpsMu.Unlock()

	var info binanceExchangeInfoResp
	if err := getPositioningJSON(fmt.Sprintf("%s/fapi/v1/exchangeInfo", baseURL), &info); err != nil {
		return nil, fmt.Errorf("binance exchangeInfo: %w", err)
	}
	var tickers []binanceTicker24h
	if err := getPositioningJSON(fmt.Sprintf("%s/fapi/v1/ticker/24hr", baseURL), &tickers); err != nil {
		return nil, fmt.Errorf("binance ticker/24hr: %w", err)
	}

	ranked := rankBinanceLiquidPerps(info.Symbols, tickers)
	if len(ranked) == 0 {
		return nil, fmt.Errorf("binance liquid perps: empty universe")
	}

	liquidPerpsMu.Lock()
	liquidPerpsCached = ranked
	liquidPerpsAt = time.Now()
	liquidPerpsMu.Unlock()

	return sliceLiquidPerps(ranked, limit), nil
}

func rankBinanceLiquidPerps(symbols []binanceExchangeSymbol, tickers []binanceTicker24h) []LiquidPerp {
	vols := make(map[string]float64, len(tickers))
	for _, t := range tickers {
		if v, err := strconv.ParseFloat(t.QuoteVolume, 64); err == nil && v > 0 {
			vols[t.Symbol] = v
		}
	}

	out := make([]LiquidPerp, 0, len(symbols))
	for _, s := range symbols {
		if s.ContractType != "PERPETUAL" || s.QuoteAsset != "USDT" || s.Status != "TRADING" {
			continue
		}
		if excludedUniverseAssets[strings.ToUpper(s.BaseAsset)] || strings.HasPrefix(s.Symbol, "1000000") {
			continue
		}
		minNotional := 5.0
		for _, f := range s.Filters {
			if f.FilterType == "MIN_NOTIONAL" {
				if v, err := strconv.ParseFloat(f.Notional, 64); err == nil && v > 0 {
					minNotional = v
				}
			}
		}
		out = append(out, LiquidPerp{
			Symbol:         s.Symbol,
			QuoteVolume24h: vols[s.Symbol],
			MinNotional:    minNotional,
		})
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].QuoteVolume24h != out[j].QuoteVolume24h {
			return out[i].QuoteVolume24h > out[j].QuoteVolume24h
		}
		return out[i].Symbol < out[j].Symbol
	})
	return out
}

func sliceLiquidPerps(all []LiquidPerp, limit int) []LiquidPerp {
	if limit > len(all) {
		limit = len(all)
	}
	out := make([]LiquidPerp, limit)
	copy(out, all[:limit])
	return out
}
