package controller

import (
	"bytes"
	"encoding/csv"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/ledongthuc/pdf"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCustomerBillStatusRejectsTargetWithSameRole(t *testing.T) {
	db := setupManageUserTestDB(t)
	target := model.User{Username: "billing-peer", Role: common.RoleAdminUser}
	require.NoError(t, db.Create(&target).Error)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/", nil)
	c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(target.Id)}}
	c.Set("role", common.RoleAdminUser)
	GetCustomerBillingStatus(c)
	require.Contains(t, recorder.Body.String(), `"success":false`)
	require.Contains(t, recorder.Body.String(), "No permission to access users of same or higher level")
}

func TestCustomerBillStaysDueUntilWalletDebtIsRepaid(t *testing.T) {
	for _, payments := range []struct {
		name   string
		online bool
	}{
		{name: "online half then offline half", online: true},
		{name: "single offline receipt"},
	} {
		t.Run(payments.name, func(t *testing.T) {
			db := setupManageUserTestDB(t)
			require.NoError(t, db.AutoMigrate(&model.TopUp{}))
			setUnitCustomerBillCurrency(t)
			issueAt := model.CustomerBillMonthStart(time.Now())
			start := issueAt.AddDate(0, -1, 0).Unix()
			user := model.User{Username: "wallet-debt-customer", CreditLimit: 50, CustomerBillingStartedAt: start}
			require.NoError(t, db.Create(&user).Error)

			seedLegacyCustomerDebt(t, user.Id, start, "delivered-chat")
			issued, err := model.IssueMonthlyCustomerBills(t.Context(), issueAt)
			require.NoError(t, err)
			require.Equal(t, 1, issued)
			page, err := model.ListCustomerBills(user.Id, 10, 0)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			billID := page.Items[0].Id
			check := func(due, repaid string, wallet int, receipts int) {
				t.Helper()
				detail := requestCustomerBillAsRoot(user.Id, billID, "", GetCustomerBill).Body.String()
				require.Equal(t, due, gjson.Get(detail, "data.outstanding_cny").String())
				require.Equal(t, "100", gjson.Get(detail, "data.original_due_quota").String())
				require.Equal(t, repaid, gjson.Get(detail, "data.repaid_cny").String())
				require.False(t, gjson.Get(detail, "data.payments_pending").Bool())
				require.Len(t, gjson.Get(detail, "data.payments").Array(), receipts)
				balance, err := model.GetUserCreditBalance(user.Id)
				require.NoError(t, err)
				require.Equal(t, wallet, balance.Quota)
				statement := requestCustomerBillAsRoot(user.Id, billID, "language=zh", ExportCustomerBill)
				content := readCustomerBillPDF(t, statement)
				require.Contains(t, content, "本期消费 ¥100.00 预充值消费 ¥0.00")
				require.Contains(t, content, "本期已回款 ¥"+repaid+" 剩余待付 到期还款日 ¥"+due)
				require.Equal(t, due == "0.00", strings.Contains(content, "本账单已结清"))
				page, err := model.ListCustomerBills(user.Id, 10, 0)
				require.NoError(t, err)
				require.Equal(t, due, page.Items[0].OutstandingCNY)
			}
			check("100.00", "0.00", -50, 0)
			offline := 100
			if payments.online {
				order := model.TopUp{UserId: user.Id, TradeNo: "wallet-debt-online", Amount: 50,
					Money: 50, PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "alipay", Status: common.TopUpStatusPending}
				require.NoError(t, order.Insert())
				alreadyDone, err := model.RechargeEpay(order.TradeNo, "alipay", "")
				require.NoError(t, err)
				require.False(t, alreadyDone)
				check("50.00", "50.00", -50, 1)
				offline = 50
			}
			result, err := model.RecordAdminCashPayment(model.FundEntry{
				UserId: user.Id, RefId: "wallet-debt-offline", QuotaDelta: int64(offline), CashFen: int64(offline) * 100,
			}, common.RoleRootUser)
			require.NoError(t, err)
			require.EqualValues(t, 50, result.WalletAdded)
			if payments.online {
				require.Zero(t, result.CreditRepaid)
				check("0.00", "100.00", 0, 2)
			} else {
				require.EqualValues(t, 50, result.CreditRepaid)
				check("0.00", "100.00", 0, 1)
			}
		})
	}
}

func TestCustomerBillUsesActualCashAfterWalletDebtIsCleared(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.TopUp{}))
	setUnitCustomerBillCurrency(t)
	issueAt := model.CustomerBillMonthStart(time.Now())
	start := issueAt.AddDate(0, -1, 0).Unix()
	user := model.User{Username: "independent-cash", CreditLimit: 50, CustomerBillingStartedAt: start}
	require.NoError(t, db.Create(&user).Error)
	seedLegacyCustomerDebt(t, user.Id, start, "overage")
	issued, err := model.IssueMonthlyCustomerBills(t.Context(), issueAt)
	require.NoError(t, err)
	require.Equal(t, 1, issued)
	page, err := model.ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	billID := page.Items[0].Id

	receiveOnline := func(number string, cash float64) {
		t.Helper()
		order := model.TopUp{UserId: user.Id, TradeNo: number, Amount: 50, Money: cash,
			PaymentProvider: model.PaymentProviderEpay, PaymentMethod: "alipay", Status: common.TopUpStatusPending}
		require.NoError(t, order.Insert())
		duplicate, err := model.RechargeEpay(order.TradeNo, "alipay", "")
		require.NoError(t, err)
		require.False(t, duplicate)
		duplicate, err = model.RechargeEpay(order.TradeNo, "alipay", "")
		require.NoError(t, err)
		require.True(t, duplicate)
	}
	receiveOnline("credit-50", 50)
	operation_setting.USDExchangeRate = 0.5
	_, err = model.RecordAdminCashPayment(model.FundEntry{UserId: user.Id, RefId: "offline-25", QuotaDelta: 50, CashFen: 2500}, common.RoleRootUser)
	require.NoError(t, err)
	checkBillCash(t, user.Id, billID, 0, 0, "75.00", "25.00")
	receiveOnline("final-25", 25)
	checkBillCash(t, user.Id, billID, 50, 0, "100.00", "0.00")
}

func TestCustomerBillRetriesPostedCashWithoutPayingLaterUsage(t *testing.T) {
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

	detail := requestCustomerBillAsRoot(user.Id, billID, "", GetCustomerBill).Body.String()
	require.True(t, gjson.Get(detail, "data.payments_pending").Bool(), detail)
	require.Equal(t, "100.00", gjson.Get(detail, "data.outstanding_cny").String())
	pdf := requestCustomerBillAsRoot(user.Id, billID, "language=zh", ExportCustomerBill)
	require.Contains(t, readCustomerBillPDF(t, pdf), "剩余待付 到期还款日 待核对")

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

func TestCustomerBillTaskRefundOnlyChangesItsPeriod(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Task{}))
	setUnitCustomerBillCurrency(t)
	current := model.CustomerBillMonthStart(time.Now())
	older := current.AddDate(0, -2, 0)
	newer := older.AddDate(0, 1, 0)
	user := model.User{Username: "independent-refund", CreditLimit: 50, CustomerBillingStartedAt: older.Unix()}
	require.NoError(t, db.Create(&user).Error)
	task := model.Task{UserId: user.Id, TaskID: "refunded-task", Quota: 50, Status: model.TaskStatusSubmitted}
	usage := task.CustomerBillUsage()
	usage.OccurredAt = older.Unix()
	credit, err := model.SettleWalletQuota(user.Id, 0, 50, usage)
	require.NoError(t, err)
	require.Equal(t, 50, credit)
	task.PrivateData.CreditConsumed = credit
	require.NoError(t, task.Insert())
	_, err = model.IssueMonthlyCustomerBills(t.Context(), newer)
	require.NoError(t, err)
	_, err = model.RecordAdminCashPayment(model.FundEntry{UserId: user.Id, RefId: "paid-older-task", QuotaDelta: 50, CashFen: 5000}, common.RoleRootUser)
	require.NoError(t, err)
	seedLegacyCustomerDebt(t, user.Id, newer.Unix(), "newer-overage")
	_, err = model.IssueMonthlyCustomerBills(t.Context(), current)
	require.NoError(t, err)
	page, err := model.ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	won, _, err := task.RefundWalletQuota(50)
	require.NoError(t, err)
	require.True(t, won)
	olderBill, err := model.GetCustomerBill(user.Id, page.Items[1].Id)
	require.NoError(t, err)
	require.EqualValues(t, -50, olderBill.AdjustmentQuota)
	require.Equal(t, "0.00", olderBill.OutstandingCNY)
	require.Equal(t, "50.00", olderBill.RepaidCNY)
	pdf := readCustomerBillPDF(t, requestCustomerBillAsRoot(user.Id, olderBill.Id, "language=zh", ExportCustomerBill))
	require.Contains(t, pdf, "出账后消费调整 -¥50.00")
	checkBillCash(t, user.Id, page.Items[0].Id, 0, 50, "0.00", "100.00")
	_, err = model.RecordAdminCashPayment(model.FundEntry{UserId: user.Id, RefId: "paid-newer-bill", QuotaDelta: 100, CashFen: 10000}, common.RoleRootUser)
	require.NoError(t, err)
	checkBillCash(t, user.Id, page.Items[0].Id, 50, 0, "100.00", "0.00")
}

func checkBillCash(t *testing.T, userID, billID, wallet, creditUsed int, paid, due string) {
	t.Helper()
	account, err := model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Equal(t, wallet, account.Quota)
	require.Equal(t, creditUsed, account.CreditUsed)
	detail := requestCustomerBillAsRoot(userID, billID, "", GetCustomerBill).Body.String()
	require.Equal(t, due, gjson.Get(detail, "data.outstanding_cny").String())
	require.Equal(t, paid, gjson.Get(detail, "data.repaid_cny").String())
	require.False(t, gjson.Get(detail, "data.payments_pending").Bool())
	page, err := model.ListCustomerBills(userID, 10, 0)
	require.NoError(t, err)
	require.Equal(t, billID, page.Items[0].Id)
	require.Equal(t, due, page.Items[0].OutstandingCNY)
	pdf := readCustomerBillPDF(t, requestCustomerBillAsRoot(userID, billID, "language=zh", ExportCustomerBill))
	require.Contains(t, pdf, "本期已回款 ¥"+paid+" 剩余待付 到期还款日 ¥"+due)
	require.Equal(t, due == "0.00", strings.Contains(pdf, "本账单已结清"))
}

func TestCustomerBillExportUsesIssuedDetailsAndExcludesOtherUsers(t *testing.T) {
	db := setupManageUserTestDB(t)
	setUnitCustomerBillCurrency(t)
	users := []model.User{{Username: "bill-customer", AffCode: "bill-a", Quota: 10, CreditLimit: 50}, {Username: "other-customer", AffCode: "bill-b", Quota: 50}}
	require.NoError(t, db.Create(&users).Error)
	issueAt := model.CustomerBillMonthStart(time.Now())
	start := issueAt.AddDate(0, -1, 0).Unix()
	for _, user := range users {
		require.NoError(t, db.Model(&user).UpdateColumn("customer_billing_started_at", start).Error)
		_, err := model.SettleWalletQuota(user.Id, 0, 40, model.CustomerBillUsage{
			Reference: "request", ModelName: "=sample-model", TokenID: 42, InputTokens: 14, OccurredAt: start,
		})
		require.NoError(t, err)
	}
	issuedCount, err := model.IssueMonthlyCustomerBills(t.Context(), issueAt)
	require.NoError(t, err)
	require.Equal(t, 2, issuedCount)
	page, err := model.ListCustomerBills(users[0].Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	issued := page.Items[0]
	releaseLog, acquired, err := service.AcquireLogExportLock(1)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(releaseLog)
	request := func(userID int, query string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
		return requestCustomerBillAsRoot(userID, issued.Id, query, handler)
	}
	statementText := func() string {
		statement := request(users[0].Id, "language=zh", ExportCustomerBill)
		require.Contains(t, statement.Header().Get("Content-Disposition"), issued.Number+".pdf")
		return readCustomerBillPDF(t, statement)
	}
	content := statementText()
	require.Contains(t, content, issued.Number)
	require.Contains(t, content, "模型服务账单")
	require.Contains(t, content, "=sample-model")
	require.Contains(t, content, "bill-customer")
	require.NotContains(t, content, "账号 #")
	require.NotContains(t, content, "消费和授信额度以出账时为准")
	require.Contains(t, content, "本期消费 ¥40.00 预充值消费 ¥10.00 授信剩余额度 ¥20.00/50.00")
	require.Contains(t, content, "本期已回款 ¥0.00 剩余待付")

	_, err = model.RecordAdminCashPayment(model.FundEntry{
		UserId: users[0].Id, RefId: "bill-partial", QuotaDelta: 10, CashFen: 1000,
	}, common.RoleRootUser)
	require.NoError(t, err)
	content = statementText()
	require.Contains(t, content, "预充值消费 ¥10.00 授信剩余额度 ¥30.00/50.00")
	require.Contains(t, content, "本期已回款 ¥10.00 剩余待付 到期还款日 ¥20.00")

	// Account credit uses the current CNY rate. Bill usage and due use the issue rate.
	require.NoError(t, model.SetUserCreditLimit(users[0].Id, 60))
	operation_setting.USDExchangeRate = 2
	content = statementText()
	require.Contains(t, content, "本期消费 ¥40.00 预充值消费 ¥10.00 授信剩余额度 ¥80.00/120.00")
	require.Contains(t, content, "本期已回款 ¥10.00 剩余待付 到期还款日 ¥20.00")
	valid := request(users[0].Id, "language=zh&detail=1", ExportCustomerBill)
	require.Contains(t, valid.Header().Get("Content-Disposition"), issued.Number+"-usage.csv")
	data, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(valid.Body.String(), "\uFEFF"))).ReadAll()
	require.NoError(t, err)
	require.Len(t, data, 2)
	require.Equal(t, "'=sample-model", data[1][2])
	require.Equal(t, "42", data[1][3])
	require.Equal(t, "14", data[1][8])
	illegal := request(users[1].Id, "language=zh", ExportCustomerBill)
	require.Contains(t, illegal.Body.String(), `"success":false`)
	require.Empty(t, illegal.Header().Get("Content-Disposition"))

	// An older writer recorded a receipt and repaid credit without attaching
	// the receipt to the issued bill. The receipt can be matched but reads
	// must leave it pending.
	legacy := model.FundEntry{
		UserId: users[0].Id, CreatedAt: time.Now().Unix(), Account: model.FundAccountCredit,
		Kind: model.FundKindARSettle, QuotaDelta: -5, CashFen: 500,
		Source: model.FundSourceAdminCash, RefType: model.FundRefAdminOp, RefId: "bill-legacy:ar",
	}
	require.NoError(t, db.Create(&legacy).Error)
	require.NoError(t, db.Model(&users[0]).UpdateColumn("credit_used", 15).Error)
	detail := request(users[0].Id, "", GetCustomerBill)
	require.True(t, gjson.Get(detail.Body.String(), "data.payments_pending").Bool(), detail.Body.String())
	require.Equal(t, "20.00", gjson.Get(detail.Body.String(), "data.outstanding_cny").String())
	list := request(users[0].Id, "", ListCustomerBills)
	require.True(t, gjson.Get(list.Body.String(), "data.items.0.payments_pending").Bool(), list.Body.String())
	require.True(t, gjson.Get(list.Body.String(), "data.status.payments_pending").Bool(), list.Body.String())
	require.Equal(t, "20.00", gjson.Get(list.Body.String(), "data.items.0.outstanding_cny").String())
	status := request(users[0].Id, "", GetCustomerBillingStatus)
	require.True(t, gjson.Get(status.Body.String(), "data.payments_pending").Bool(), status.Body.String())
	require.Equal(t, "5", gjson.Get(status.Body.String(), "data.pending_repayment_quota").String())
	require.Contains(t, statementText(), "剩余待付 到期还款日 待核对")
	var allocations int64
	require.NoError(t, db.Model(&model.CustomerBillAllocation{}).Where("fund_entry_id = ?", legacy.Id).Count(&allocations).Error)
	require.Zero(t, allocations)

	_, err = model.RecordAdminCashPayment(model.FundEntry{
		UserId: users[0].Id, RefId: "bill-after-recovery", QuotaDelta: 5, CashFen: 500,
	}, common.RoleRootUser)
	require.NoError(t, err)
	detail = request(users[0].Id, "", GetCustomerBill)
	require.False(t, gjson.Get(detail.Body.String(), "data.payments_pending").Bool(), detail.Body.String())
	require.Equal(t, "10.00", gjson.Get(detail.Body.String(), "data.outstanding_cny").String())
	list = request(users[0].Id, "", ListCustomerBills)
	require.False(t, gjson.Get(list.Body.String(), "data.status.payments_pending").Bool(), list.Body.String())
	require.Equal(t, "10.00", gjson.Get(list.Body.String(), "data.items.0.outstanding_cny").String())
	require.Contains(t, statementText(), "本期已回款 ¥20.00 剩余待付 到期还款日 ¥10.00")

	require.NoError(t, db.Delete(&users[0]).Error)
	content = statementText()
	require.Contains(t, content, "预充值消费 ¥10.00 授信剩余额度 -")
}

func setUnitCustomerBillCurrency(t *testing.T) {
	t.Helper()
	oldRate, oldUnit := operation_setting.USDExchangeRate, common.QuotaPerUnit
	operation_setting.USDExchangeRate, common.QuotaPerUnit = 1, 1
	t.Cleanup(func() { operation_setting.USDExchangeRate, common.QuotaPerUnit = oldRate, oldUnit })
}

func requestCustomerBillAsRoot(userID, billID int, query string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest("GET", "/?"+query, nil)
	c.Set("role", common.RoleRootUser)
	c.Set("id", 1)
	c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(userID)}, {Key: "bill_id", Value: strconv.Itoa(billID)}}
	handler(c)
	return recorder
}

func readCustomerBillPDF(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	require.Equal(t, "application/pdf", response.Header().Get("Content-Type"), response.Body.String())
	reader, err := pdf.NewReader(bytes.NewReader(response.Body.Bytes()), int64(response.Body.Len()))
	require.NoError(t, err)
	require.Equal(t, 1, reader.NumPage())
	content, err := reader.Page(1).GetPlainText(nil)
	require.NoError(t, err)
	return strings.Join(strings.Fields(content), " ")
}

// Import a pre-ceiling ledger entry for repayment compatibility tests.
func seedLegacyCustomerDebt(t *testing.T, id int, at int64, ref string) {
	t.Helper()
	require.NoError(t, model.DB.Model(&model.User{}).Where("id = ?", id).Updates(map[string]any{"quota": -50, "credit_used": 50}).Error)
	require.NoError(t, model.DB.Create(&model.CustomerBillEvent{UserID: id, EventKey: ref, Kind: "charge", PeriodAt: at, Quota: 100, CreditQuota: 50, RemainingQuota: 50, WalletDebtQuota: 50, Requests: 1, CustomerBillUsage: model.CustomerBillUsage{Reference: ref, ModelName: "test-model", OccurredAt: at}}).Error)
}
