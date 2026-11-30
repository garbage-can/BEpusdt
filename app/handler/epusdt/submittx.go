package epusdt

import (
	"github.com/gin-gonic/gin"
	"github.com/v03413/bepusdt/app/task"
)

type submitTxHashReq struct {
	BlockTransactionId string `json:"block_transaction_id" binding:"required"`
}

// SubmitTxHash 手动提交交易哈希补单（收银台公开接口）
// POST /pay/submit-tx-hash/:trade_id  body: {"block_transaction_id": "..."}
// 校验通过后订单进入确认流程，由现有 tradeConfirmHandle 等确认数后落账并回调商户。
func (Epusdt) SubmitTxHash(ctx *gin.Context) {
	tradeId := ctx.Param("trade_id")

	var req submitTxHashReq
	if err := ctx.ShouldBindJSON(&req); err != nil {
		ctx.JSON(200, respFailJson("invalid params"))
		return
	}

	// 与 Info 一致的指纹校验，避免绕过收银台的客户端绑定
	if _, ok := loadPayOrder(ctx, tradeId); !ok {
		return
	}

	order, err := task.SubmitTxHash(tradeId, req.BlockTransactionId)
	if err != nil {
		ctx.JSON(200, respFailJson(err.Error()))
		return
	}

	ctx.JSON(200, respSuccJson(gin.H{
		"trade_id":             order.TradeId,
		"status":               order.Status,
		"block_transaction_id": order.RefHash,
	}))
}
