package controller

import (
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
)

// The prepay branch of reputationly/new-api's handleFundOperation (cb4ae28a6).
// ManageUser has already checked the administrator's access to the account.
func handleFundOperation(c *gin.Context, user *model.User, req ManageRequest) {
	ref := strings.TrimSpace(req.Ref)
	remark := strings.TrimSpace(req.Remark)
	if req.Op != "prepay" || req.Value <= 0 || req.Value > common.MaxWalletQuota ||
		req.CashFen <= 0 || req.CashFen > common.MaxWalletQuota ||
		ref == "" || utf8.RuneCountInString(ref) > 255 || utf8.RuneCountInString(remark) > 255 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	fundRemark := ref
	if remark != "" {
		fundRemark += " | " + remark
		runes := []rune(fundRemark)
		fundRemark = string(runes[:min(len(runes), 255)])
	}

	result, err := model.RecordAdminCashPayment(model.FundEntry{
		UserId: user.Id, QuotaDelta: int64(req.Value), CashFen: req.CashFen,
		RefId: ref, OperatorId: c.GetInt("id"), Remark: fundRemark,
	}, c.GetInt("role"))
	if err != nil {
		switch {
		case errors.Is(err, model.ErrUserQuotaPermission):
			common.ApiErrorT(c, "No permission to update users of same or higher permission level")
		case errors.Is(err, model.ErrPaymentReferenceRecorded):
			common.ApiErrorT(c, "This payment reference has already been recorded")
		default:
			common.SysError(fmt.Sprintf("failed to record offline payment for user %d: %v", user.Id, err))
			common.ApiErrorT(c, "Failed to record offline payment")
		}
		return
	}

	repaid, wallet := int(result.CreditRepaid), int(result.WalletAdded)
	recordManageAuditFor(c, user.Id, "user.manage", map[string]any{
		"action": "fund_op", "op": req.Op, "username": user.Username, "id": user.Id,
		"value": req.Value, "cash_fen": req.CashFen, "ref": ref,
		"remark": remark, "credit_repaid": repaid, "wallet_added": wallet,
	})
	message := common.NewMessage("Offline payment recorded, amount received: {{amount}}, credit repaid: {{repaid}}, added to wallet: {{wallet}}", map[string]any{
		"amount": fmt.Sprintf("¥%d.%02d", req.CashFen/100, req.CashFen%100),
		"repaid": logger.FormatQuota(int(repaid)),
		"wallet": logger.FormatQuota(wallet),
	})
	model.RecordTopupLog(user.Id, message, "", "offline", "admin")
	common.ApiSuccess(c, gin.H{"credit_repaid": repaid, "wallet_added": wallet})
}
