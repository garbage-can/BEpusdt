package task

import (
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
	"github.com/v03413/bepusdt/app/conf"
	"github.com/v03413/bepusdt/app/model"
	"github.com/v03413/bepusdt/app/utils"
)

// 真实链上验证（默认跳过）：SUBMITTX_LIVE=1 go test ./app/task/ -run TestSubmitTxHashLive -v
// 使用真实主网交易哈希，验证 按哈希取交易 → 解析 → 匹配 → MarkConfirming 全链路。

func TestSubmitTxHashLiveTron(t *testing.T) {
	if os.Getenv("SUBMITTX_LIVE") != "1" {
		t.Skip("set SUBMITTX_LIVE=1 to run live chain tests")
	}
	initTaskTestEnv(t, nil)

	// 真实主网 USDT-TRC20 转账（TronGrid events API 抓取）
	const hash = "409665002e53ae344f01fb5d9d8db78804dd722dfa2ba6b3d22cffc1b7e8d1ff"
	const recv = "TJfNvyYjVJrMcoQNqBVc8u7gu7sVAmkX5m"
	txTime := time.UnixMilli(1796032665000)

	// 负例：金额不符的订单应验证失败（且不占用哈希）
	createTestOrder(t, model.Order{
		OrderId:   "live-tron-neg",
		TradeId:   "live-tron-neg",
		TradeType: model.UsdtTrc20,
		Rate:      "1.00",
		Amount:    "11",
		Money:     "11.00",
		Address:   recv,
		Status:    model.OrderStatusWaiting,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: txTime.Add(time.Hour),
	}, txTime.Add(-time.Hour))
	if _, err := SubmitTxHash("live-tron-neg", hash); !errors.Is(err, ErrSubmitVerifyFailed) {
		t.Fatalf("negative case: got %v, want ErrSubmitVerifyFailed", err)
	}

	// 正例：金额/地址/时间窗全符 → 进入确认流程
	createTestOrder(t, model.Order{
		OrderId:   "live-tron-pos",
		TradeId:   "live-tron-pos",
		TradeType: model.UsdtTrc20,
		Rate:      "1.00",
		Amount:    "10",
		Money:     "10.00",
		Address:   recv,
		Status:    model.OrderStatusWaiting,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: txTime.Add(time.Hour),
	}, txTime.Add(-time.Hour))

	updated, err := SubmitTxHash("live-tron-pos", hash)
	if err != nil {
		t.Fatalf("positive case: %v", err)
	}
	if updated.Status != model.OrderStatusConfirming {
		t.Fatalf("status %d, want confirming(%d)", updated.Status, model.OrderStatusConfirming)
	}
	if updated.RefHash != hash {
		t.Fatalf("ref_hash %q, want %q", updated.RefHash, hash)
	}
	t.Logf("tron live ok: order confirming, block=%d from=%s", updated.RefBlockNum, updated.FromAddress)
}

func TestSubmitTxHashLiveEvm(t *testing.T) {
	if os.Getenv("SUBMITTX_LIVE") != "1" {
		t.Skip("set SUBMITTX_LIVE=1 to run live chain tests")
	}
	// 测试环境出口走代理，utils.NewHttpClient 不读代理环境变量，注入走环境代理的客户端
	initTaskTestEnv(t, map[model.ConfKey]string{model.RpcEndpointBsc: "https://bsc-dataseed.binance.org"})
	oldClient := submitHttpClient
	submitHttpClient = func() *http.Client {
		return &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyFromEnvironment}}
	}
	t.Cleanup(func() { submitHttpClient = oldClient })

	endpoint := model.Endpoint(model.Network(conf.Bsc))
	client := submitHttpClient()

	latest, err := evmRpcCall(client, endpoint, "eth_blockNumber", `[]`)
	if err != nil {
		t.Fatalf("eth_blockNumber: %v", err)
	}
	latestNum := utils.HexStr2Int(latest.String()).Int64()

	// 公共节点 eth_getLogs 限额严，改从整块交易里找一笔 USDT transfer 调用作 fixture
	blockNum := latestNum - 3
	block, err := evmRpcCall(client, endpoint, "eth_getBlockByNumber", fmt.Sprintf(`["0x%x",true]`, blockNum))
	if err != nil {
		t.Fatalf("eth_getBlockByNumber: %v", err)
	}
	txTime := time.Unix(utils.HexStr2Int(block.Get("timestamp").String()).Int64(), 0)

	var hash, recv string
	var amount decimal.Decimal
	for _, tx := range block.Get("transactions").Array() {
		if !strings.EqualFold(tx.Get("to").String(), conf.UsdtBep20) {
			continue
		}
		input := tx.Get("input").String()
		if len(input) != 138 || !strings.HasPrefix(input, "0xa9059cbb") { // transfer(address,uint256)
			continue
		}
		raw, ok := big.NewInt(0).SetString(input[74:], 16)
		if !ok {
			continue
		}
		amt := decimal.NewFromBigInt(raw, model.GetContractDecimal(conf.UsdtBep20))
		if amt.LessThan(decimal.NewFromInt(1)) {
			continue
		}
		hash = tx.Get("hash").String()
		recv = "0x" + input[34:74]
		amount = amt
		break
	}
	if hash == "" {
		t.Skip("no suitable BSC USDT transfer found in block")
	}

	createTestOrder(t, model.Order{
		OrderId:   "live-evm-pos",
		TradeId:   "live-evm-pos",
		TradeType: model.UsdtBep20,
		Rate:      "1.00",
		Amount:    amount.String(),
		Money:     amount.String(),
		Address:   recv,
		Status:    model.OrderStatusWaiting,
		ApiType:   model.OrderApiTypeEpusdt,
		ExpiredAt: txTime.Add(time.Hour),
	}, txTime.Add(-time.Hour))

	updated, err := SubmitTxHash("live-evm-pos", hash)
	if err != nil {
		t.Fatalf("evm positive case: %v (hash=%s recv=%s amount=%s)", err, hash, recv, amount)
	}
	if updated.Status != model.OrderStatusConfirming {
		t.Fatalf("status %d, want confirming(%d)", updated.Status, model.OrderStatusConfirming)
	}
	t.Logf("evm live ok: hash=%s amount=%s block=%d", hash, amount, updated.RefBlockNum)
}
