package task

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/spf13/cast"
	"github.com/tidwall/gjson"
	"github.com/v03413/bepusdt/app/conf"
	"github.com/v03413/bepusdt/app/log"
	"github.com/v03413/bepusdt/app/model"
	"github.com/v03413/bepusdt/app/utils"
	"github.com/v03413/tronprotocol/api"
	"github.com/v03413/tronprotocol/core"
)

// SubmitTxHash 手动提交交易哈希补单（收银台公开接口，移植自 Epusdt 的 SubmitCashierManualPayment 设计）。
//
// 流程：
//  1. 订单必须处于等待支付状态（过期/取消/已成功订单不支持，与 Epusdt 收银台变体一致）；
//  2. 先查哈希是否已被其他订单占用（防重放），在请求 RPC 之前拦截，避免探测烧 RPC 配额；
//  3. 按订单网络取链上交易并解析为 transfer（Tron 走 gRPC，EVM 走 JSON-RPC）；
//  4. 用现有 orderTransferMatch 做地址/金额/时间窗校验（交易时间必须在订单创建与过期之间）；
//  5. 校验通过后调用 MarkConfirming 进入现有确认流程，由各链 tradeConfirmHandle 等确认数后落账。
//
// v1 支持 Tron 与 EVM 系网络；Solana/Aptos/TON 暂不支持。
var (
	ErrSubmitOrderNotFound   = errors.New("order not found")
	ErrSubmitOrderNotWaiting = errors.New("order not waiting payment")
	ErrSubmitHashUsed        = errors.New("hash already processed")
	ErrSubmitUnsupported     = errors.New("unsupported network for submit tx hash")
	ErrSubmitVerifyFailed    = errors.New("transaction verification failed")
	ErrSubmitRateLimited     = errors.New("too many requests, try again later")
)

var submitTxLast sync.Map // key: trade_id, value: time.Time（简单限流，防公开接口被刷 RPC）

// submitHttpClient EVM RPC 客户端（变量形式便于测试注入代理等传输配置）
var submitHttpClient = utils.NewHttpClient

const submitTxCooldown = time.Second * 5

func SubmitTxHash(tradeId, hash string) (model.Order, error) {
	tradeId = strings.TrimSpace(tradeId)
	hash = strings.TrimSpace(hash)
	if tradeId == "" || hash == "" {
		return model.Order{}, ErrSubmitVerifyFailed
	}

	if v, ok := submitTxLast.Load(tradeId); ok && time.Since(v.(time.Time)) < submitTxCooldown {
		return model.Order{}, ErrSubmitRateLimited
	}
	submitTxLast.Store(tradeId, time.Now())

	order, ok := model.GetTradeOrder(tradeId)
	if !ok {
		return model.Order{}, ErrSubmitOrderNotFound
	}
	if order.Status != model.OrderStatusWaiting {
		return model.Order{}, ErrSubmitOrderNotWaiting
	}

	network := tradeNetwork(order.TradeType)

	canonical, err := normalizeSubmitHash(network, hash)
	if err != nil {
		return model.Order{}, err
	}

	// 防重放：同一哈希不能被两个订单使用（在请求 RPC 前拦截）
	if err := ensureHashUnused(order, canonical); err != nil {
		return model.Order{}, err
	}

	var transfers []transfer
	switch network {
	case conf.Tron:
		transfers, err = fetchTronTransfersByHash(canonical)
	case conf.Ethereum, conf.Bsc, conf.Polygon, conf.Arbitrum, conf.Base, conf.Xlayer, conf.Plasma:
		transfers, err = fetchEvmTransfersByHash(network, canonical)
	default:
		return model.Order{}, ErrSubmitUnsupported
	}
	if err != nil {
		log.Task.Warn("submit tx hash fetch failed:", order.TradeId, err)
		return model.Order{}, ErrSubmitVerifyFailed
	}

	for _, t := range transfers {
		if !model.IsAmountValid(t.TradeType, t.Amount) {
			continue
		}
		if !orderTransferMatch(order, t) {
			continue
		}
		if err := order.MarkConfirming(t.BlockNum, t.FromAddress, t.TxHash, t.Timestamp, t.Amount); err != nil {
			log.Task.Warn("submit tx hash mark confirming failed:", err)
			return model.Order{}, ErrSubmitVerifyFailed
		}
		log.Task.Info("submit tx hash accepted:", order.TradeId, t.TxHash)
		updated, _ := model.GetTradeOrder(order.TradeId)
		return updated, nil
	}

	return model.Order{}, ErrSubmitVerifyFailed
}

func tradeNetwork(t model.TradeType) string {
	if c, ok := model.GetAllTradeConfig()[string(t)]; ok {
		return string(c.Network)
	}
	return ""
}

// normalizeSubmitHash 规范化哈希：Tron 为 64 位 hex（无 0x），EVM 为 0x + 64 位 hex（小写）。
func normalizeSubmitHash(network, hash string) (string, error) {
	body := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(hash, "0x"), "0X"))
	if len(body) != 64 {
		return "", ErrSubmitVerifyFailed
	}
	if _, err := hex.DecodeString(body); err != nil {
		return "", ErrSubmitVerifyFailed
	}
	if network == conf.Tron {
		return body, nil
	}
	return "0x" + body, nil
}

// ensureHashUnused 检查哈希是否已被其他订单占用（大小写/0x 前缀等价形式都查）。
func ensureHashUnused(order model.Order, canonical string) error {
	candidates := equivalentHashForms(canonical)
	var existing model.Order
	res := model.Db.Where("ref_hash IN (?) AND id != ?", candidates, order.ID).Limit(1).Find(&existing)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return ErrSubmitHashUsed
	}
	return nil
}

func equivalentHashForms(canonical string) []string {
	body := strings.ToLower(strings.TrimPrefix(strings.TrimPrefix(canonical, "0x"), "0X"))
	forms := []string{body, strings.ToUpper(body), "0x" + body, "0x" + strings.ToUpper(body), "0X" + body, "0X" + strings.ToUpper(body)}
	seen := make(map[string]struct{})
	out := make([]string, 0, len(forms))
	for _, f := range forms {
		if _, ok := seen[f]; ok {
			continue
		}
		seen[f] = struct{}{}
		out = append(out, f)
	}
	return out
}

// fetchTronTransfersByHash 按哈希取 Tron 交易并解析为 transfer 列表（TRX 原生 + TRC20 transfer/transferFrom）。
func fetchTronTransfersByHash(hash string) ([]transfer, error) {
	txid, err := hex.DecodeString(hash)
	if err != nil {
		return nil, err
	}

	conn, err := tr.client()
	if err != nil {
		return nil, err
	}
	client := api.NewWalletClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	tx, err := client.GetTransactionById(ctx, &api.BytesMessage{Value: txid})
	if err != nil {
		return nil, err
	}
	if tx == nil || tx.GetRawData() == nil {
		return nil, errors.New("transaction not found")
	}
	// 合约执行结果必须成功
	for _, ret := range tx.GetRet() {
		if ret.GetContractRet() != core.Transaction_Result_SUCCESS {
			return nil, errors.New("transaction is not successful")
		}
	}

	info, err := client.GetTransactionInfoById(ctx, &api.BytesMessage{Value: txid})
	if err != nil {
		return nil, err
	}
	if info == nil || info.GetBlockNumber() <= 0 {
		return nil, errors.New("transaction is not confirmed")
	}
	if info.GetReceipt().GetResult() != core.Transaction_Result_SUCCESS {
		return nil, errors.New("transaction receipt is not successful")
	}

	timestamp := time.UnixMilli(info.GetBlockTimeStamp())
	blockNum := cast.ToInt(info.GetBlockNumber())
	transfers := make([]transfer, 0)

	for _, contract := range tx.GetRawData().GetContract() {
		switch contract.GetType() {
		case core.Transaction_Contract_TransferContract:
			foo := &core.TransferContract{}
			if err := contract.GetParameter().UnmarshalTo(foo); err != nil {
				continue
			}
			transfers = append(transfers, transfer{
				Network:     conf.Tron,
				TxHash:      hash,
				Amount:      decimal.NewFromBigInt(new(big.Int).SetInt64(foo.Amount), -6),
				FromAddress: tr.base58CheckEncode(foo.OwnerAddress),
				RecvAddress: tr.base58CheckEncode(foo.ToAddress),
				Timestamp:   timestamp,
				TradeType:   model.TronTrx,
				BlockNum:    blockNum,
			})
		case core.Transaction_Contract_TriggerSmartContract:
			foo := &core.TriggerSmartContract{}
			if err := contract.GetParameter().UnmarshalTo(foo); err != nil {
				continue
			}
			data := foo.GetData()
			if len(data) < 4 {
				continue
			}
			var tradeType model.TradeType = "None"
			if bytes.Equal(foo.GetContractAddress(), usdtTrc20ContractAddress) {
				tradeType = model.UsdtTrc20
			} else if bytes.Equal(foo.GetContractAddress(), usdcTrc20ContractAddress) {
				tradeType = model.UsdcTrc20
			} else {
				continue
			}
			if bytes.Equal(data[:4], []byte{0xa9, 0x05, 0x9c, 0xbb}) { // transfer
				receiver, amount := tr.parseTrc20ContractTransfer(data)
				if amount != nil {
					transfers = append(transfers, transfer{
						Network:     conf.Tron,
						TxHash:      hash,
						Amount:      decimal.NewFromBigInt(amount, model.GetTradeDecimal(tradeType)),
						FromAddress: tr.base58CheckEncode(foo.OwnerAddress),
						RecvAddress: receiver,
						Timestamp:   timestamp,
						TradeType:   tradeType,
						BlockNum:    blockNum,
					})
				}
			}
			if bytes.Equal(data[:4], []byte{0x23, 0xb8, 0x72, 0xdd}) { // transferFrom
				from, to, amount := tr.parseTrc20ContractTransferFrom(data)
				if amount != nil {
					transfers = append(transfers, transfer{
						Network:     conf.Tron,
						TxHash:      hash,
						Amount:      decimal.NewFromBigInt(amount, model.GetTradeDecimal(tradeType)),
						FromAddress: from,
						RecvAddress: to,
						Timestamp:   timestamp,
						TradeType:   tradeType,
						BlockNum:    blockNum,
					})
				}
			}
		}
	}

	if len(transfers) == 0 {
		return nil, errors.New("no transfer found in transaction")
	}
	return transfers, nil
}

// fetchEvmTransfersByHash 按哈希取 EVM 交易回执并解析为 transfer 列表（ERC20 Transfer 日志 + 原生币转账）。
func fetchEvmTransfersByHash(network, hash string) ([]transfer, error) {
	endpoint := model.Endpoint(model.Network(network))
	if endpoint == "" {
		return nil, fmt.Errorf("no rpc endpoint for %s", network)
	}
	client := submitHttpClient()

	receipt, err := evmRpcCall(client, endpoint, "eth_getTransactionReceipt", fmt.Sprintf(`["%s"]`, hash))
	if err != nil {
		return nil, err
	}
	if !receipt.Exists() || receipt.Type == gjson.Null {
		return nil, errors.New("transaction not found")
	}
	if receipt.Get("status").String() != "0x1" {
		return nil, errors.New("transaction is not successful")
	}
	blockNumHex := receipt.Get("blockNumber").String()
	blockNum := int(utils.HexStr2Int(blockNumHex).Int64())

	block, err := evmRpcCall(client, endpoint, "eth_getBlockByNumber", fmt.Sprintf(`["%s",false]`, blockNumHex))
	if err != nil {
		return nil, err
	}
	timestamp := time.Unix(utils.HexStr2Int(block.Get("timestamp").String()).Int64(), 0)

	transfers := parseEvmReceiptTransfers(network, hash, receipt, blockNum, timestamp)

	// 原生币转账（input 为 0x 且 value > 0）
	tx, err := evmRpcCall(client, endpoint, "eth_getTransactionByHash", fmt.Sprintf(`["%s"]`, hash))
	if err == nil && tx.Exists() && tx.Type != gjson.Null {
		if nativeType, ok := evmNativeTradeType(network); ok && tx.Get("input").String() == "0x" {
			valStr := tx.Get("value").String()
			if len(valStr) > 2 {
				if amount, ok := big.NewInt(0).SetString(valStr[2:], 16); ok && amount.Sign() > 0 && tx.Get("to").String() != "" {
					transfers = append(transfers, transfer{
						Network:     network,
						FromAddress: tx.Get("from").String(),
						RecvAddress: tx.Get("to").String(),
						Amount:      decimal.NewFromBigInt(amount, -18),
						TxHash:      hash,
						BlockNum:    blockNum,
						Timestamp:   timestamp,
						TradeType:   nativeType,
					})
				}
			}
		}
	}

	if len(transfers) == 0 {
		return nil, errors.New("no transfer found in transaction")
	}
	return transfers, nil
}

// parseEvmReceiptTransfers 解析回执中的 ERC20 Transfer 日志（与 parseEventTransfer 相同的解析规则）。
func parseEvmReceiptTransfers(network, hash string, receipt gjson.Result, blockNum int, timestamp time.Time) []transfer {
	transfers := make([]transfer, 0)
	for _, itm := range receipt.Get("logs").Array() {
		contract := itm.Get("address").String()
		tradeType, ok := model.GetContractTrade(contract)
		if !ok {
			continue
		}
		topics := itm.Get("topics").Array()
		if len(topics) < 3 || topics[0].String() != evmTransferEvent {
			continue
		}
		amount, ok := big.NewInt(0).SetString(strings.TrimPrefix(itm.Get("data").String(), "0x"), 16)
		if !ok || amount.Sign() <= 0 {
			continue
		}
		transfers = append(transfers, transfer{
			Network:     network,
			FromAddress: fmt.Sprintf("0x%s", topics[1].String()[26:]),
			RecvAddress: fmt.Sprintf("0x%s", topics[2].String()[26:]),
			Amount:      decimal.NewFromBigInt(amount, model.GetContractDecimal(contract)),
			TxHash:      hash,
			BlockNum:    blockNum,
			Timestamp:   timestamp,
			TradeType:   tradeType,
		})
	}
	return transfers
}

func evmNativeTradeType(network string) (model.TradeType, bool) {
	switch network {
	case conf.Bsc:
		return model.BscBnb, true
	case conf.Ethereum:
		return model.EthereumEth, true
	default:
		return "", false
	}
}

func evmRpcCall(client *http.Client, endpoint, method, params string) (gjson.Result, error) {
	post := []byte(fmt.Sprintf(`{"jsonrpc":"2.0","method":"%s","params":%s,"id":1}`, method, params))
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*10)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewBuffer(post))
	if err != nil {
		return gjson.Result{}, err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return gjson.Result{}, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return gjson.Result{}, err
	}
	data := gjson.ParseBytes(body)
	if data.Get("error").Exists() {
		return gjson.Result{}, fmt.Errorf("%s rpc error: %s", method, data.Get("error").String())
	}
	return data.Get("result"), nil
}
