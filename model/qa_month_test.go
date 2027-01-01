package model

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"testing"
	"time"
)

func TestQABeijing(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1)
	truncateTables(t)
	u := createReserveTestUser(t, 0)
	require.NoError(t, DB.Model(&u).Update("credit_limit", 500).Error)
	at := time.Date(2024, 2, 29, 16, 0, 0, 0, time.UTC)
	require.Equal(t, at.Unix(), CustomerBillMonthStart(at).Unix())
	startCustomerBillingForTest(t, u.Id, at.Add(-time.Hour).Unix())
	for i, q := range []int{30, 40} {
		_, e := SettleWalletQuota(u.Id, 0, q, CustomerBillUsage{Reference: []string{"feb", "mar"}[i], ModelName: "test", OccurredAt: at.Unix() - 1 + int64(i)})
		require.NoError(t, e)
	}
	for _, want := range []int{1, 0} {
		n, e := IssueMonthlyCustomerBills(t.Context(), at)
		require.NoError(t, e)
		require.Equal(t, want, n)
	}
	var b CustomerBill
	require.NoError(t, DB.Where("user_id = ?", u.Id).First(&b).Error)
	require.EqualValues(t, 30, b.Totals.Quota)
	require.Equal(t, at.Unix(), b.End)
	bal, e := GetUserCreditBalance(u.Id)
	require.NoError(t, e)
	require.Equal(t, 70, bal.CreditUsed)
}
func TestQAReceipt(t *testing.T) {
	testCustomerBillCurrency(t, 1, 1)
	truncateTables(t)
	u := createReserveTestUser(t, 0)
	entry := FundEntry{UserId: u.Id, QuotaDelta: 10, CashFen: 1000, RefId: "QA-BANK"}
	ch := make(chan error, 8)
	for i := 0; i < 8; i++ {
		go func() { _, e := RecordAdminCashPayment(entry, common.RoleRootUser); ch <- e }()
	}
	n := 0
	for i := 0; i < 8; i++ {
		if e := <-ch; e == nil {
			n++
		} else {
			require.ErrorIs(t, e, ErrPaymentReferenceRecorded)
		}
	}
	require.Equal(t, 1, n)
	bal, e := GetUserCreditBalance(u.Id)
	require.NoError(t, e)
	require.Equal(t, 10, bal.Quota)
}
