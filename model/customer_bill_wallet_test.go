package model

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
)

// Seed historical debt produced before the hard limit. New charges must
// never manufacture these rows to exercise repayment and refund compatibility.
func seedHistoricalOverage(t *testing.T, id, cash, credit, held, amount, debt int, fact CustomerBillUsage) {
	t.Helper()
	require.NoError(t, DB.Model(&User{}).Where("id = ?", id).Updates(map[string]any{"quota": cash, "credit_used": credit, "wallet_reserved_quota": held}).Error)
	require.NoError(t, recordCustomerBillCharge(DB, id, amount, credit, int64(debt), fact))
}

func TestWalletBillIgnoresOtherRequestsReservations(t *testing.T) {
	truncateTables(t)
	testCustomerBillCurrency(t, 1, 1)
	user := createCustomerBillPaymentTestUser(t)
	issueAt := CustomerBillMonthStart(time.Now())
	start := issueAt.AddDate(0, -1, 0).Unix()
	startCustomerBillingForTest(t, user.Id, start)
	require.NoError(t, SetUserCreditLimit(user.Id, 0))
	require.NoError(t, IncreaseUserQuota(user.Id, 80, true))
	for _, quota := range []int{50, 20} {
		reserved, err := TryReserveUserQuota(user.Id, quota)
		require.NoError(t, err)
		require.True(t, reserved)
	}

	seedHistoricalOverage(t, user.Id, -10, 0, 50, 40, 0, CustomerBillUsage{
		Reference: "settled-with-active-reservation", OccurredAt: start,
	})
	seedHistoricalOverage(t, user.Id, -60, 0, 50, 50, 10, CustomerBillUsage{
		Reference: "wallet-overage-with-active-reservation", OccurredAt: start + 1,
	})
	issued, err := issueNextMonthlyCustomerBill(t.Context(), user.Id, issueAt)
	require.NoError(t, err)
	require.True(t, issued)
	page, err := ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	bill := page.Items[0]
	require.EqualValues(t, 80, bill.Totals.WalletQuota)
	require.Equal(t, "10.00", bill.OutstandingCNY)

	_, err = RecordAdminCashPayment(FundEntry{
		UserId: user.Id, RefId: "wallet-overage-with-active-reservation", QuotaDelta: 10, CashFen: 1000,
	}, common.RoleRootUser)
	require.NoError(t, err)
	paid, err := GetCustomerBill(user.Id, bill.Id)
	require.NoError(t, err)
	require.Equal(t, "0.00", paid.OutstandingCNY)
	require.Equal(t, "10.00", paid.RepaidCNY)
	require.False(t, paid.PaymentsPending)
	balance, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, -50, balance.Quota)

	_, err = SettleWalletQuota(user.Id, 50, 0)
	require.NoError(t, err)
	balance, err = GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Zero(t, balance.Quota)
}

func testWalletBillPaysOldestBillIndependently(t *testing.T) {
	user := createCustomerBillPaymentTestUser(t)
	october := time.Date(2026, time.October, 1, 0, 0, 0, 0, customerBillTimezone)
	november := october.AddDate(0, 1, 0)
	december := november.AddDate(0, 1, 0)
	require.NoError(t, DB.Model(&user).UpdateColumn("credit_limit", 50).Error)
	startCustomerBillingForTest(t, user.Id, october.Unix())
	seedHistoricalOverage(t, user.Id, -50, 50, 0, 100, 50, CustomerBillUsage{
		Reference: "october-wallet-and-credit", OccurredAt: october.Unix(),
	})
	issued, err := issueNextMonthlyCustomerBill(t.Context(), user.Id, november)
	require.NoError(t, err)
	require.True(t, issued)

	pay := func(amount int, ref string) CashInflowResult {
		t.Helper()
		result, err := RecordAdminCashPayment(FundEntry{
			UserId: user.Id, RefId: user.AffCode + ref, QuotaDelta: int64(amount), CashFen: int64(amount) * 100,
		}, common.RoleRootUser)
		require.NoError(t, err)
		return result
	}
	require.EqualValues(t, 50, pay(50, "-october").CreditRepaid)
	require.NoError(t, SetUserCreditLimit(user.Id, 90))
	reserved, err := TryReserveUserQuota(user.Id, 10)
	require.NoError(t, err)
	require.True(t, reserved)
	_, err = SettleWalletQuota(user.Id, 10, 20, CustomerBillUsage{
		Reference: "november-credit", OccurredAt: november.Unix(),
	})
	require.NoError(t, err)

	// Account quota repays November credit. Cash settles the older October bill.
	result := pay(50, "-both")
	require.EqualValues(t, 20, result.CreditRepaid)
	require.EqualValues(t, 30, result.WalletAdded)
	issued, err = issueNextMonthlyCustomerBill(t.Context(), user.Id, december)
	require.NoError(t, err)
	require.True(t, issued)
	page, err := ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	newer, err := GetCustomerBill(user.Id, page.Items[0].Id)
	require.NoError(t, err)
	require.Equal(t, "0.00", newer.RepaidAtIssueCNY)
	require.Equal(t, "20.00", newer.OutstandingCNY)
	older, err := GetCustomerBill(user.Id, page.Items[1].Id)
	require.NoError(t, err)
	require.Equal(t, "100.00", older.RepaidCNY)
	require.Equal(t, "0.00", older.OutstandingCNY)
}

func TestTaskRefundCancelsItsUnpaidWalletDebt(t *testing.T) {
	truncateTables(t)
	testCustomerBillCurrency(t, 1, 1)
	user := createCustomerBillPaymentTestUser(t)
	require.NoError(t, SetUserCreditLimit(user.Id, 50))

	task := Task{UserId: user.Id, TaskID: "task-wallet-overage", Quota: 100, Status: TaskStatusSubmitted}
	task.PrivateData.CreditConsumed = 50
	require.NoError(t, task.Insert())
	seedHistoricalOverage(t, user.Id, -50, 50, 0, 100, 50, task.CustomerBillUsage())
	issueAt := CustomerBillMonthStart(time.Now()).AddDate(0, 1, 0)
	issued, err := issueNextMonthlyCustomerBill(t.Context(), user.Id, issueAt)
	require.NoError(t, err)
	require.True(t, issued)
	_, err = RecordAdminCashPayment(FundEntry{
		UserId: user.Id, RefId: "task-wallet-overage", QuotaDelta: 50, CashFen: 5000,
	}, common.RoleRootUser)
	require.NoError(t, err)
	won, _, err := task.RefundWalletQuota(100)
	require.NoError(t, err)
	require.True(t, won)

	page, err := ListCustomerBills(user.Id, 10, 0)
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	bill, err := GetCustomerBill(user.Id, page.Items[0].Id)
	require.NoError(t, err)
	require.Equal(t, "0.00", bill.OutstandingCNY)
	require.Equal(t, "50.00", bill.RepaidCNY)
	require.EqualValues(t, -100, bill.AdjustmentQuota)
	require.False(t, bill.PaymentsPending)
	balance, err := GetUserCreditBalance(user.Id)
	require.NoError(t, err)
	require.Equal(t, 50, balance.Quota)
}
