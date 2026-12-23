package binance

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/adshao/go-binance/v2/futures"
	"github.com/stretchr/testify/assert"
	"nofx/trader/testutil"
	"nofx/trader/types"
)

// ============================================================
// 1. BinanceFuturesTestSuite - Inherits base test suite
// ============================================================

// BinanceFuturesTestSuite Binance Futures trader test suite
// Inherits TraderTestSuite and adds Binance Futures specific mock logic
type BinanceFuturesTestSuite struct {
	*testutil.TraderTestSuite // Embeds base test suite
	mockServer                *httptest.Server
}

// NewBinanceFuturesTestSuite Creates Binance Futures test suite
func NewBinanceFuturesTestSuite(t *testing.T) *BinanceFuturesTestSuite {
	// Create mock HTTP server
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return different mock responses based on URL path
		path := r.URL.Path

		var respBody interface{}

		switch {
		// Mock GetBalance - /fapi/v2/balance
		case path == "/fapi/v2/balance":
			respBody = []map[string]interface{}{
				{
					"accountAlias":       "test",
					"asset":              "USDT",
					"balance":            "10000.00",
					"crossWalletBalance": "10000.00",
					"crossUnPnl":         "100.50",
					"availableBalance":   "8000.00",
					"maxWithdrawAmount":  "8000.00",
				},
			}

		// Mock GetAccount - /fapi/v2/account
		case path == "/fapi/v2/account":
			respBody = map[string]interface{}{
				"totalWalletBalance":    "10000.00",
				"availableBalance":      "8000.00",
				"totalUnrealizedProfit": "100.50",
				"assets": []map[string]interface{}{
					{
						"asset":                  "USDT",
						"walletBalance":          "10000.00",
						"unrealizedProfit":       "100.50",
						"marginBalance":          "10100.50",
						"maintMargin":            "200.00",
						"initialMargin":          "2000.00",
						"positionInitialMargin":  "2000.00",
						"openOrderInitialMargin": "0.00",
						"crossWalletBalance":     "10000.00",
						"crossUnPnl":             "100.50",
						"availableBalance":       "8000.00",
						"maxWithdrawAmount":      "8000.00",
					},
				},
			}

		// Mock GetPositions - /fapi/v2/positionRisk
		case path == "/fapi/v2/positionRisk":
			respBody = []map[string]interface{}{
				{
					"symbol":           "BTCUSDT",
					"positionAmt":      "0.5",
					"entryPrice":       "50000.00",
					"markPrice":        "50500.00",
					"unRealizedProfit": "250.00",
					"liquidationPrice": "45000.00",
					"leverage":         "10",
					"positionSide":     "LONG",
				},
			}

		// Mock GetMarketPrice - /fapi/v1/ticker/price and /fapi/v2/ticker/price
		case path == "/fapi/v1/ticker/price" || path == "/fapi/v2/ticker/price":
			symbol := r.URL.Query().Get("symbol")
			if symbol == "" {
				// Return all prices
				respBody = []map[string]interface{}{
					{"Symbol": "BTCUSDT", "Price": "50000.00", "Time": 1234567890},
					{"Symbol": "ETHUSDT", "Price": "3000.00", "Time": 1234567890},
				}
			} else if symbol == "INVALIDUSDT" {
				// Return error
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"code": -1121,
					"msg":  "Invalid symbol.",
				})
				return
			} else {
				// Return single price (note: even with symbol parameter, return array)
				price := "50000.00"
				if symbol == "ETHUSDT" {
					price = "3000.00"
				}
				respBody = []map[string]interface{}{
					{
						"Symbol": symbol,
						"Price":  price,
						"Time":   1234567890,
					},
				}
			}

		// Mock ExchangeInfo - /fapi/v1/exchangeInfo
		case path == "/fapi/v1/exchangeInfo":
			respBody = map[string]interface{}{
				"symbols": []map[string]interface{}{
					{
						"symbol":             "BTCUSDT",
						"status":             "TRADING",
						"baseAsset":          "BTC",
						"quoteAsset":         "USDT",
						"pricePrecision":     2,
						"quantityPrecision":  3,
						"baseAssetPrecision": 8,
						"quotePrecision":     8,
						"filters": []map[string]interface{}{
							{
								"filterType": "PRICE_FILTER",
								"minPrice":   "0.01",
								"maxPrice":   "1000000",
								"tickSize":   "0.01",
							},
							{
								"filterType": "LOT_SIZE",
								"minQty":     "0.001",
								"maxQty":     "10000",
								"stepSize":   "0.001",
							},
						},
					},
					{
						"symbol":             "ETHUSDT",
						"status":             "TRADING",
						"baseAsset":          "ETH",
						"quoteAsset":         "USDT",
						"pricePrecision":     2,
						"quantityPrecision":  3,
						"baseAssetPrecision": 8,
						"quotePrecision":     8,
						"filters": []map[string]interface{}{
							{
								"filterType": "PRICE_FILTER",
								"minPrice":   "0.01",
								"maxPrice":   "100000",
								"tickSize":   "0.01",
							},
							{
								"filterType": "LOT_SIZE",
								"minQty":     "0.001",
								"maxQty":     "10000",
								"stepSize":   "0.001",
							},
						},
					},
				},
			}

		// Mock CreateOrder - /fapi/v1/order (POST)
		case path == "/fapi/v1/order" && r.Method == "POST":
			symbol := r.FormValue("symbol")
			if symbol == "" {
				symbol = "BTCUSDT"
			}
			respBody = map[string]interface{}{
				"orderId":       123456,
				"symbol":        symbol,
				"status":        "FILLED",
				"clientOrderId": r.FormValue("newClientOrderId"),
				"price":         r.FormValue("price"),
				"avgPrice":      r.FormValue("price"),
				"origQty":       r.FormValue("quantity"),
				"executedQty":   r.FormValue("quantity"),
				"cumQty":        r.FormValue("quantity"),
				"cumQuote":      "1000.00",
				"timeInForce":   r.FormValue("timeInForce"),
				"type":          r.FormValue("type"),
				"reduceOnly":    r.FormValue("reduceOnly") == "true",
				"side":          r.FormValue("side"),
				"positionSide":  r.FormValue("positionSide"),
				"stopPrice":     r.FormValue("stopPrice"),
				"workingType":   r.FormValue("workingType"),
			}

		// Mock CreateAlgoOrder - /fapi/v1/algoOrder (POST), used by
		// SetStopLoss/SetTakeProfit. Enforces the mocked symbol's price
		// precision the same way real Binance does (-1111), so a test can
		// actually prove the caller rounds the trigger price first instead
		// of just trusting a lenient mock to echo back whatever was sent.
		case path == "/fapi/v1/algoOrder" && r.Method == "POST":
			symbol := r.FormValue("symbol")
			triggerPrice := r.FormValue("triggerPrice")
			maxDecimals := 2 // matches BTCUSDT/ETHUSDT tickSize 0.01 above
			if dot := strings.IndexByte(triggerPrice, '.'); dot >= 0 && len(triggerPrice)-dot-1 > maxDecimals {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"code": -1111,
					"msg":  "Precision is over the maximum defined for this asset.",
				})
				return
			}
			respBody = map[string]interface{}{
				"algoId":        123456,
				"clientAlgoId":  r.FormValue("clientAlgoId"),
				"symbol":        symbol,
				"side":          r.FormValue("side"),
				"positionSide":  r.FormValue("positionSide"),
				"orderType":     r.FormValue("type"),
				"triggerPrice":  triggerPrice,
				"algoStatus":    "WORKING",
				"workingType":   r.FormValue("workingType"),
				"closePosition": r.FormValue("closePosition") == "true",
			}

		// Mock CancelOrder - /fapi/v1/order (DELETE)
		case path == "/fapi/v1/order" && r.Method == "DELETE":
			respBody = map[string]interface{}{
				"orderId": 123456,
				"symbol":  r.URL.Query().Get("symbol"),
				"status":  "CANCELED",
			}

		// Mock ListOpenOrders - /fapi/v1/openOrders
		case path == "/fapi/v1/openOrders":
			respBody = []map[string]interface{}{}

		// Mock ListOpenAlgoOrders - /fapi/v1/openAlgoOrders
		case path == "/fapi/v1/openAlgoOrders" && r.Method == "GET":
			respBody = []map[string]interface{}{}

		// Mock CancelAlgoOrder - /fapi/v1/algoOrder (DELETE)
		case path == "/fapi/v1/algoOrder" && r.Method == "DELETE":
			respBody = map[string]interface{}{
				"algoId": 123456,
				"code":   "200",
				"msg":    "success",
			}

		// Mock CancelAllAlgoOpenOrders - /fapi/v1/algoOpenOrders (DELETE)
		case path == "/fapi/v1/algoOpenOrders" && r.Method == "DELETE":
			respBody = map[string]interface{}{
				"code": 200,
				"msg":  "success",
			}

		// Mock CancelAllOrders - /fapi/v1/allOpenOrders (DELETE)
		case path == "/fapi/v1/allOpenOrders" && r.Method == "DELETE":
			respBody = map[string]interface{}{
				"code": 200,
				"msg":  "The operation of cancel all open order is done.",
			}

		// Mock SetLeverage - /fapi/v1/leverage
		case path == "/fapi/v1/leverage":
			// Convert string to integer
			leverageStr := r.FormValue("leverage")
			leverage := 10 // default value
			if leverageStr != "" {
				// Note: here we return an integer directly, not a string
				fmt.Sscanf(leverageStr, "%d", &leverage)
			}
			respBody = map[string]interface{}{
				"leverage":         leverage,
				"maxNotionalValue": "1000000",
				"symbol":           r.FormValue("symbol"),
			}

		// Mock SetMarginType - /fapi/v1/marginType
		case path == "/fapi/v1/marginType":
			respBody = map[string]interface{}{
				"code": 200,
				"msg":  "success",
			}

		// Mock ChangePositionMode - /fapi/v1/positionSide/dual
		case path == "/fapi/v1/positionSide/dual":
			respBody = map[string]interface{}{
				"code": 200,
				"msg":  "success",
			}

		// Mock ServerTime - /fapi/v1/time
		case path == "/fapi/v1/time":
			respBody = map[string]interface{}{
				"serverTime": 1234567890000,
			}

		// Default: empty response
		default:
			respBody = map[string]interface{}{}
		}

		// Serialize response
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(respBody)
	}))

	// Create futures.Client and configure to use mock server
	client := futures.NewClient("test_api_key", "test_secret_key")
	client.BaseURL = mockServer.URL
	client.HTTPClient = mockServer.Client()

	// Create FuturesTrader
	traderInstance := &FuturesTrader{
		client:        client,
		cacheDuration: 0, // disable cache for testing
	}

	// Create base suite
	baseSuite := testutil.NewTraderTestSuite(t, traderInstance)

	return &BinanceFuturesTestSuite{
		TraderTestSuite: baseSuite,
		mockServer:      mockServer,
	}
}

// Cleanup cleans up resources
func (s *BinanceFuturesTestSuite) Cleanup() {
	if s.mockServer != nil {
		s.mockServer.Close()
	}
	s.TraderTestSuite.Cleanup()
}

// ============================================================
// 2. Run common tests using BinanceFuturesTestSuite
// ============================================================

// TestFuturesTrader_InterfaceCompliance tests interface compliance
func TestFuturesTrader_InterfaceCompliance(t *testing.T) {
	var _ types.Trader = (*FuturesTrader)(nil)
}

// TestFuturesTrader_CommonInterface runs all common interface tests using test suite
func TestFuturesTrader_CommonInterface(t *testing.T) {
	// Create test suite
	suite := NewBinanceFuturesTestSuite(t)
	defer suite.Cleanup()

	// Run all common interface tests
	suite.RunAllTests()
}

// ============================================================
// 3. Binance Futures specific unit tests
// ============================================================

// TestNewFuturesTrader tests creating Binance Futures trader
func TestNewFuturesTrader(t *testing.T) {
	// Create mock HTTP server
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path

		var respBody interface{}

		switch path {
		case "/fapi/v1/time":
			respBody = map[string]interface{}{
				"serverTime": 1234567890000,
			}
		case "/fapi/v1/positionSide/dual":
			respBody = map[string]interface{}{
				"code": 200,
				"msg":  "success",
			}
		default:
			respBody = map[string]interface{}{}
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(respBody)
	}))
	defer mockServer.Close()

	// Test successful creation
	t1 := NewFuturesTrader("test_api_key", "test_secret_key", "test_user")

	// Modify client to use mock server
	t1.client.BaseURL = mockServer.URL
	t1.client.HTTPClient = mockServer.Client()

	assert.NotNil(t, t1)
	assert.NotNil(t, t1.client)
	assert.Equal(t, 15*time.Second, t1.cacheDuration)
}

// TestCalculatePositionSize tests position size calculation
func TestCalculatePositionSize(t *testing.T) {
	ft := &FuturesTrader{}

	tests := []struct {
		name         string
		balance      float64
		riskPercent  float64
		price        float64
		leverage     int
		wantQuantity float64
	}{
		{
			name:         "normal calculation",
			balance:      10000,
			riskPercent:  2,
			price:        50000,
			leverage:     10,
			wantQuantity: 0.04, // (10000 * 0.02 * 10) / 50000 = 0.04
		},
		{
			name:         "high leverage",
			balance:      10000,
			riskPercent:  1,
			price:        3000,
			leverage:     20,
			wantQuantity: 0.6667, // (10000 * 0.01 * 20) / 3000 = 0.6667
		},
		{
			name:         "low risk",
			balance:      5000,
			riskPercent:  0.5,
			price:        50000,
			leverage:     5,
			wantQuantity: 0.0025, // (5000 * 0.005 * 5) / 50000 = 0.0025
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			quantity := ft.CalculatePositionSize(tt.balance, tt.riskPercent, tt.price, tt.leverage)
			assert.InDelta(t, tt.wantQuantity, quantity, 0.0001, "calculated position size is incorrect")
		})
	}
}

// TestGetBrOrderID tests order ID generation
func TestGetBrOrderID(t *testing.T) {
	// Test 3 times to ensure each generated ID is unique
	ids := make(map[string]bool)
	for i := 0; i < 3; i++ {
		id := getBrOrderID()

		// Check format
		assert.True(t, strings.HasPrefix(id, "x-KzrpZaP9"), "order ID should start with x-KzrpZaP9")

		// Check length (should be <= 32)
		assert.LessOrEqual(t, len(id), 32, "order ID length should not exceed 32 characters")

		// Check uniqueness
		assert.False(t, ids[id], "order ID should be unique")
		ids[id] = true
	}
}

// TestSetStopLoss_RoundsToSymbolPricePrecision pins down a real production
// incident: an ATR-computed stop price (e.g. peak - 2.5*ATR) is an arbitrary
// float with many decimals, and the mocked BTCUSDT tickSize (0.01, 2
// decimals) rejects anything more precise with -1111 "Precision is over the
// maximum defined for this asset" - exactly what happened live for ICPUSDT.
// SetStopLoss/SetTakeProfit must round through FormatPrice before sending.
func TestSetStopLoss_RoundsToSymbolPricePrecision(t *testing.T) {
	suite := NewBinanceFuturesTestSuite(t)
	defer suite.Cleanup()
	trader := suite.Trader.(*FuturesTrader)

	err := trader.SetStopLoss("BTCUSDT", "LONG", 0.01, 50000.123456789)
	assert.NoError(t, err, "an over-precise price must be rounded to the symbol's tick size, not rejected")
}

func TestSetTakeProfit_RoundsToSymbolPricePrecision(t *testing.T) {
	suite := NewBinanceFuturesTestSuite(t)
	defer suite.Cleanup()
	trader := suite.Trader.(*FuturesTrader)

	err := trader.SetTakeProfit("BTCUSDT", "LONG", 0.01, 51000.987654321)
	assert.NoError(t, err, "an over-precise price must be rounded to the symbol's tick size, not rejected")
}

func readRequestParam(r *http.Request, key string) string {
	if v := r.URL.Query().Get(key); v != "" {
		return v
	}
	if r.Body != nil {
		b, _ := io.ReadAll(r.Body)
		if vals, err := url.ParseQuery(string(b)); err == nil {
			if v := vals.Get(key); v != "" {
				return v
			}
		}
	}
	return ""
}

func newTestFuturesTraderWithHandler(t *testing.T, handler http.HandlerFunc) (*FuturesTrader, func()) {
	t.Helper()
	srv := httptest.NewServer(handler)
	client := futures.NewClient("test_api_key", "test_secret_key")
	client.BaseURL = srv.URL
	client.HTTPClient = srv.Client()
	return &FuturesTrader{client: client, cacheDuration: 0}, srv.Close
}

func TestGetOpenOrders_AlgoErrorPropagationAndBenignResponses(t *testing.T) {
	t.Run("transient algo list error fails closed instead of returning empty slice", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/openAlgoOrders":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":-1001,"msg":"Internal error; unable to process your request."}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		defer cleanup()

		orders, err := tr.GetOpenOrders("XRPUSDT")
		assert.Error(t, err, "GetOpenOrders must propagate transient Algo list errors so callers fail closed")
		assert.Nil(t, orders)
		assert.Contains(t, err.Error(), "open algo orders")
	})

	t.Run("normal empty algo list succeeds cleanly", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders", "/fapi/v1/openAlgoOrders":
				_, _ = w.Write([]byte(`[]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		defer cleanup()

		orders, err := tr.GetOpenOrders("XRPUSDT")
		assert.NoError(t, err)
		assert.Empty(t, orders)
	})

	t.Run("benign no-algo-orders response succeeds cleanly", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/openAlgoOrders":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2011,"msg":"No open algo orders found."}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		defer cleanup()

		orders, err := tr.GetOpenOrders("XRPUSDT")
		assert.NoError(t, err)
		assert.Empty(t, orders)
	})

	t.Run("returns active Algo SHORT stop-loss order", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/openAlgoOrders":
				_, _ = w.Write([]byte(`[{
					"algoId": 987654,
					"symbol": "XRPUSDT",
					"side": "BUY",
					"positionSide": "SHORT",
					"orderType": "STOP_MARKET",
					"triggerPrice": "0.8520",
					"quantity": "27.6",
					"algoStatus": "NEW"
				}]`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		defer cleanup()

		orders, err := tr.GetOpenOrders("XRPUSDT")
		assert.NoError(t, err)
		if assert.Len(t, orders, 1) {
			assert.Equal(t, "987654", orders[0].OrderID)
			assert.Equal(t, "STOP_MARKET", orders[0].Type)
			assert.Equal(t, "SHORT", orders[0].PositionSide)
			assert.Equal(t, "BUY", orders[0].Side)
			assert.InDelta(t, 0.8520, orders[0].StopPrice, 1e-9)
		}
	})
}

func TestCancelStopLossOrders_FailsClosedOnListOrCancelErrors(t *testing.T) {
	t.Run("algo list failure aborts before canceling any legacy stop", func(t *testing.T) {
		cancelCalls := 0
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/fapi/v1/openOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[{"orderId":111,"symbol":"XRPUSDT","type":"STOP_MARKET","positionSide":"SHORT"}]`))
			case r.URL.Path == "/fapi/v1/openAlgoOrders" && r.Method == "GET":
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"code":-1001,"msg":"Service unavailable"}`))
			case r.Method == "DELETE":
				cancelCalls++
				_, _ = w.Write([]byte(`{"code":200}`))
			}
		})
		defer cleanup()

		err := tr.CancelStopLossOrders("XRPUSDT")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "open algo orders")
		assert.Equal(t, 0, cancelCalls, "must not cancel legacy orders when Algo list fails")
	})

	t.Run("legacy list failure aborts before canceling any algo stop", func(t *testing.T) {
		cancelCalls := 0
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/fapi/v1/openOrders" && r.Method == "GET":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":-1001,"msg":"Bad gateway"}`))
			case r.URL.Path == "/fapi/v1/openAlgoOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[{"algoId":222,"symbol":"XRPUSDT","orderType":"STOP_MARKET","positionSide":"SHORT"}]`))
			case r.Method == "DELETE":
				cancelCalls++
				_, _ = w.Write([]byte(`{"code":"200"}`))
			}
		})
		defer cleanup()

		err := tr.CancelStopLossOrders("XRPUSDT")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "list open orders")
		assert.Equal(t, 0, cancelCalls, "must not cancel Algo stop when legacy list fails")
	})

	t.Run("cancels only Algo stop-loss and keeps take-profit intact", func(t *testing.T) {
		var canceledAlgoIDs []string
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/fapi/v1/openOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/fapi/v1/openAlgoOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[
					{"algoId":301,"symbol":"XRPUSDT","orderType":"STOP_MARKET","positionSide":"SHORT","triggerPrice":"0.8520"},
					{"algoId":302,"symbol":"XRPUSDT","orderType":"TAKE_PROFIT_MARKET","positionSide":"SHORT","triggerPrice":"0.6000"}
				]`))
			case r.URL.Path == "/fapi/v1/algoOrder" && r.Method == "DELETE":
				canceledAlgoIDs = append(canceledAlgoIDs, readRequestParam(r, "algoId"))
				_, _ = w.Write([]byte(`{"algoId":301,"code":"200","msg":"success"}`))
			}
		})
		defer cleanup()

		err := tr.CancelStopLossOrders("XRPUSDT")
		assert.NoError(t, err)
		assert.Equal(t, []string{"301"}, canceledAlgoIDs)
	})

	t.Run("partial cancel failure returns error so caller never places duplicate stop", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/fapi/v1/openOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[]`))
			case r.URL.Path == "/fapi/v1/openAlgoOrders" && r.Method == "GET":
				_, _ = w.Write([]byte(`[
					{"algoId":401,"symbol":"XRPUSDT","orderType":"STOP_MARKET"},
					{"algoId":402,"symbol":"XRPUSDT","orderType":"STOP_MARKET"}
				]`))
			case r.URL.Path == "/fapi/v1/algoOrder" && r.Method == "DELETE":
				if readRequestParam(r, "algoId") == "402" {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = w.Write([]byte(`{"code":-1001,"msg":"cancel timeout"}`))
					return
				}
				_, _ = w.Write([]byte(`{"algoId":401,"code":"200","msg":"success"}`))
			}
		})
		defer cleanup()

		err := tr.CancelStopLossOrders("XRPUSDT")
		if assert.Error(t, err) {
			assert.Contains(t, err.Error(), "Algo ID 402")
		}
	})

	t.Run("benign no-algo-orders error succeeds when no legacy stops exist", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/openAlgoOrders":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2011,"msg":"No algo orders"}`))
			}
		})
		defer cleanup()

		assert.NoError(t, tr.CancelStopLossOrders("XRPUSDT"))
	})
}

func TestCancelTakeProfitAndStopOrders_AlgoErrorPropagation(t *testing.T) {
	t.Run("CancelTakeProfitOrders fails closed on algo list error", func(t *testing.T) {
		tr, cleanup := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/openAlgoOrders":
				w.WriteHeader(http.StatusBadGateway)
				_, _ = w.Write([]byte(`{"code":-1001,"msg":"upstream error"}`))
			}
		})
		defer cleanup()

		err := tr.CancelTakeProfitOrders("XRPUSDT")
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "open algo orders")
	})

	t.Run("CancelStopOrders propagates real algo cancel error and ignores benign no-algo error", func(t *testing.T) {
		trErr, cleanupErr := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/algoOpenOrders":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"code":-1001,"msg":"rate limited"}`))
			}
		})
		defer cleanupErr()
		assert.Error(t, trErr.CancelStopOrders("XRPUSDT"))

		trBenign, cleanupBenign := newTestFuturesTraderWithHandler(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/fapi/v1/openOrders":
				_, _ = w.Write([]byte(`[]`))
			case "/fapi/v1/algoOpenOrders":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":-2011,"msg":"No open algo orders"}`))
			}
		})
		defer cleanupBenign()
		assert.NoError(t, trBenign.CancelStopOrders("XRPUSDT"))
	})
}
