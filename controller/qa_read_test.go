package controller

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestQAReadOnlyAfterRecovery(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}))
	setUnitCustomerBillCurrency(t)
	issueAt := model.CustomerBillMonthStart(time.Now())
	start := issueAt.AddDate(0, -1, 0).Unix()
	user := model.User{Username: "pending-cash-retry", CreditLimit: 300, CustomerBillingStartedAt: start}
	require.NoError(t, db.Create(&user).Error)
	_, err := model.SettleWalletQuota(user.Id, 0, 100, model.CustomerBillUsage{Reference: "issued-usage", OccurredAt: start})
	require.NoError(t, err)
	count, err := model.IssueMonthlyCustomerBills(t.Context(), issueAt)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	page, err := model.ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	billID := page.Items[0].Id
	_, err = model.SettleWalletQuota(user.Id, 0, 50, model.CustomerBillUsage{Reference: "unissued-usage"})
	require.NoError(t, err)

	operation_setting.USDExchangeRate = 0
	order := model.TopUp{UserId: user.Id, TradeNo: "queued-cash", Amount: 175, Money: 175,
		PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "alipay", Status: common.TopUpStatusPending}
	require.NoError(t, order.Insert())
	alreadyDone, err := model.RechargeEpay(order.TradeNo, "alipay", "")
	require.NoError(t, err)
	require.False(t, alreadyDone)
	account, err := model.GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, 25, account.Quota)
	require.Zero(t, account.CreditUsed)

	operation_setting.USDExchangeRate = 1
	detail := requestCustomerBillAsRoot(user.Id, billID, "", GetCustomerBill).Body.String()
	require.True(t, gjson.Get(detail, "data.payments_pending").Bool(), detail)
	require.Equal(t, "100.00", gjson.Get(detail, "data.outstanding_cny").String())
	pdf := requestCustomerBillAsRoot(user.Id, billID, "language=zh", ExportCustomerBill)
	require.Contains(t, readCustomerBillPDF(t, pdf), "剩余待付 到期还款日 待核对")

	again := requestCustomerBillAsRoot(user.Id, billID, "", GetCustomerBill).Body.String()
	require.True(t, gjson.Get(again, "data.payments_pending").Bool(), again)
	var n int64
	require.NoError(t, db.Model(&model.CustomerBillAllocation{}).Count(&n).Error)
	require.Zero(t, n)
	var receipt model.FundEntry
	require.NoError(t, db.Where("user_id = ? AND ref_id = ?", user.Id, order.TradeNo).Take(&receipt).Error)
	// Same timestamp as the original receipt. The newer charge spends its wallet
	// balance and starts fresh debt that the receipt must not apply to.
	_, err = model.SettleWalletQuota(user.Id, 0, 50, model.CustomerBillUsage{
		Reference: "later-usage", OccurredAt: receipt.CreatedAt,
	})
	require.NoError(t, err)
	operation_setting.USDExchangeRate = 1
	require.NoError(t, model.RetryPendingCustomerBillCash(t.Context()))
	require.NoError(t, model.RetryPendingCustomerBillCash(t.Context()))
	checkBillCash(t, user.Id, billID, 0, 25, "100.00", "0.00")
	count, err = model.IssueMonthlyCustomerBills(t.Context(), issueAt.AddDate(0, 1, 0))
	require.NoError(t, err)
	require.Equal(t, 1, count)
	page, err = model.ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	checkBillCash(t, user.Id, page.Items[0].Id, 0, 25, "50.00", "25.00")
}
