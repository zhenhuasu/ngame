package handler

import (
	"github.com/gin-gonic/gin"

	walletv1 "ngame/api/gen/go/wallet/v1"
	"ngame/pkg/httpx"
)

// GetWalletBalance 查询当前玩家金币余额。余额权威来源是 wallet 账本。
func (h *Handlers) GetWalletBalance(c *gin.Context) {
	resp, err := h.Wallet.GetBalance(c.Request.Context(), &walletv1.GetBalanceRequest{
		PlayerId: httpx.PlayerID(c),
	})
	if err != nil {
		fail(c, err)
		return
	}
	httpx.OK(c, gin.H{"balance": resp.GetBalance()})
}
