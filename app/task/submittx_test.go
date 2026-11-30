package task

import (
	"errors"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/tidwall/gjson"
	"github.com/v03413/bepusdt/app/conf"
	"github.com/v03413/bepusdt/app/model"
)

const testHashBody = "abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"

func TestNormalizeSubmitHash(t *testing.T) {
	cases := []struct {
		network, in, want string
		wantErr           bool
	}{
		{conf.Tron, testHashBody, testHashBody, false},
		{conf.Tron, "0x" + testHashBody, testHashBody, false},
		{conf.Tron, "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789", testHashBody, false},
		{conf.Bsc, testHashBody, "0x" + testHashBody, false},
		{conf.Bsc, "0X" + testHashBody, "0x" + testHashBody, false},
		{conf.Bsc, "0x1234", "", true},
		{conf.Tron, "zz" + testHashBody[2:], "", true},
		{conf.Tron, "", "", true},
	}
	for _, c := range cases {
		got, err := normalizeSubmitHash(c.network, c.in)
		if c.wantErr {
			if err == nil {
				t.Errorf("normalize(%s, %q): want error, got %q", c.network, c.in, got)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("normalize(%s, %q): got %q err %v, want %q", c.network, c.in, got, err, c.want)
		}
	}
}

func TestEquivalentHashForms(t *testing.T) {
	forms := equivalentHashForms("0x" + testHashBody)
	want := map[string]bool{
		testHashBody: true, "ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789": true,
		"0x" + testHashBody: true, "0xABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789": true,
		"0X" + testHashBody: true, "0XABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789": true,
	}
	if len(forms) != len(want) {
		t.Fatalf("forms %v, want %d entries", forms, len(want))
	}
	for _, f := range forms {
		if !want[f] {
			t.Errorf("unexpected form %q", f)
		}
	}
}

func TestSubmitTxHashOrderNotFound(t *testing.T) {
	initTaskTestEnv(t, nil)
	_, err := SubmitTxHash("trade-not-exist-1", testHashBody)
	if !errors.Is(err, ErrSubmitOrderNotFound) {
		t.Fatalf("got %v, want ErrSubmitOrderNotFound", err)
	}
}

func TestSubmitTxHashRateLimit(t *testing.T) {
	initTaskTestEnv(t, nil)
	_, _ = SubmitTxHash("trade-rate-limit-1", testHashBody)
	_, err := SubmitTxHash("trade-rate-limit-1", testHashBody)
	if !errors.Is(err, ErrSubmitRateLimited) {
		t.Fatalf("got %v, want ErrSubmitRateLimited", err)
	}
}

func TestSubmitTxHashNotWaiting(t *testing.T) {
	initTaskTestEnv(t, nil)
	now := time.Now()
	createTestOrder(t, model.Order{
		OrderId:   "m-expired",
		TradeId:   "trade-expired-1",
		TradeType: model.UsdtTrc20,
		Rate:      "1.00",
		Amount:    "10.0001",
		Money:     "10.00",
		Address:   "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		Status:    model.OrderStatusExpired,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: now.Add(time.Hour),
	}, now)

	_, err := SubmitTxHash("trade-expired-1", testHashBody)
	if !errors.Is(err, ErrSubmitOrderNotWaiting) {
		t.Fatalf("got %v, want ErrSubmitOrderNotWaiting", err)
	}
}

func TestSubmitTxHashUsed(t *testing.T) {
	initTaskTestEnv(t, nil)
	now := time.Now()
	createTestOrder(t, model.Order{
		OrderId:   "m-used",
		TradeId:   "trade-used-a",
		TradeType: model.UsdtTrc20,
		Rate:      "1.00",
		Amount:    "10.0001",
		Money:     "10.00",
		Address:   "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		Status:    model.OrderStatusSuccess,
		ApiType:   model.OrderApiTypeEpusdt,
		RefHash:   testHashBody,
		ExpiredAt: now.Add(time.Hour),
	}, now)
	createTestOrder(t, model.Order{
		OrderId:   "m-waiting",
		TradeId:   "trade-used-b",
		TradeType: model.UsdtTrc20,
		Rate:      "1.00",
		Amount:    "10.0002",
		Money:     "10.00",
		Address:   "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t",
		Status:    model.OrderStatusWaiting,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: now.Add(time.Hour),
	}, now)

	// 大写 + 0x 前缀的等价形式也必须被防重放拦截（且在请求 RPC 之前）
	_, err := SubmitTxHash("trade-used-b", "0xABCDEF0123456789ABCDEF0123456789ABCDEF0123456789ABCDEF0123456789")
	if !errors.Is(err, ErrSubmitHashUsed) {
		t.Fatalf("got %v, want ErrSubmitHashUsed", err)
	}
}

func TestSubmitTxHashUnsupported(t *testing.T) {
	initTaskTestEnv(t, nil)
	now := time.Now()
	createTestOrder(t, model.Order{
		OrderId:   "m-solana",
		TradeId:   "trade-solana-1",
		TradeType: model.UsdtSolana,
		Rate:      "1.00",
		Amount:    "10.0001",
		Money:     "10.00",
		Address:   "F7p3dFrjRTbtRp8FRF6qHLomXbKRBzpvBLjtQcfcgmNe",
		Status:    model.OrderStatusWaiting,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: now.Add(time.Hour),
	}, now)

	_, err := SubmitTxHash("trade-solana-1", testHashBody)
	if !errors.Is(err, ErrSubmitUnsupported) {
		t.Fatalf("got %v, want ErrSubmitUnsupported", err)
	}
}

func TestParseEvmReceiptTransfers(t *testing.T) {
	initTaskTestEnv(t, nil)
	// BSC USDT (18 位小数) Transfer 日志 fixture：from 0x1111...1111 -> to 0x2222...2222，金额 10.5
	receiptJSON := `{
		"status": "0x1",
		"blockNumber": "0x1234",
		"logs": [{
			"address": "0x55d398326f99059ff775485246999027b3197955",
			"topics": [
				"0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef",
				"0x0000000000000000000000001111111111111111111111111111111111111111",
				"0x0000000000000000000000002222222222222222222222222222222222222222"
			],
			"data": "0x00000000000000000000000000000000000000000000000091b77e5e5d9a0000",
			"transactionHash": "0x` + testHashBody + `"
		}, {
			"address": "0x0000000000000000000000000000000000000000",
			"topics": ["0xddf252ad1be2c89b69c2b068fc378daa952ba7f163c4a11628f55a4df523b3ef"],
			"data": "0x00"
		}]
	}`
	receipt := gjson.Parse(receiptJSON)
	ts := time.Unix(1700000000, 0)
	got := parseEvmReceiptTransfers(conf.Bsc, "0x"+testHashBody, receipt, 0x1234, ts)
	if len(got) != 1 {
		t.Fatalf("got %d transfers, want 1", len(got))
	}
	tr := got[0]
	if tr.TradeType != model.UsdtBep20 {
		t.Errorf("trade type %s, want %s", tr.TradeType, model.UsdtBep20)
	}
	if tr.FromAddress != "0x1111111111111111111111111111111111111111" {
		t.Errorf("from %s", tr.FromAddress)
	}
	if tr.RecvAddress != "0x2222222222222222222222222222222222222222" {
		t.Errorf("recv %s", tr.RecvAddress)
	}
	if !tr.Amount.Equal(decimal.RequireFromString("10.5")) {
		t.Errorf("amount %s, want 10.5", tr.Amount)
	}
	if tr.BlockNum != 0x1234 || !tr.Timestamp.Equal(ts) {
		t.Errorf("block/time mismatch: %d %v", tr.BlockNum, tr.Timestamp)
	}
}
