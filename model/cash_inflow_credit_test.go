package model

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ported from reputationly/new-api's TestRechargeAlipay_ApplyCashToCredit.
// Epay charges CNY. Discounts change the paid amount independently of quota.
func TestRechargeEpayApplyCashToCredit(t *testing.T) {
	original := common.QuotaPerUnit
	common.QuotaPerUnit = 1
	t.Cleanup(func() { common.QuotaPerUnit = original })
	for _, tc := range []struct {
		name                    string
		debt, purchased, repaid int
		paidFen, repaidFen      int64
		orderMoney              float64
	}{
		{"overpayment", 3, 10, 3, 101, 30, 1.01},
		{"partial repayment", 3, 2, 2, 99, 99, 0.99},
		{"no debt", 0, 10, 0, 100, 0, 1.005},
		{"negative historical debt", -3, 10, 0, 100, 0, 1},
		{"long trade number", 3, 10, 3, 105, 32, 1.05},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncateTables(t)
			u := createReserveTestUser(t, 0)
			require.NoError(t, DB.Model(&u).Update("credit_used", tc.debt).Error)
			tradeNo := "cash-inflow"
			if tc.name == "long trade number" {
				tradeNo = strings.Repeat("a", 255)
			}
			order := TopUp{UserId: u.Id, TradeNo: tradeNo, PaymentProvider: PaymentProviderEpay,
				Money: tc.orderMoney, Amount: int64(tc.purchased), Status: common.TopUpStatusPending}
			require.NoError(t, order.Insert())
			duplicate, err := RechargeEpay(tradeNo, "alipay", "")
			require.NoError(t, err)
			assert.False(t, duplicate)
			duplicate, err = RechargeEpay(tradeNo, "alipay", "")
			require.NoError(t, err)
			assert.True(t, duplicate)
			require.NoError(t, DB.First(&u, u.Id).Error)
			assert.Equal(t, tc.purchased-tc.repaid, u.Quota)
			assert.Equal(t, tc.debt-tc.repaid, u.CreditUsed)
			assert.Equal(t, tc.repaid, u.CreditSettled)
			var entries []FundEntry
			require.NoError(t, DB.Where("ref_type = ?", FundRefTopUp).Order("id").Find(&entries).Error)
			require.NotEmpty(t, entries)
			prepay := entries[0]
			assert.Equal(t, FundAccountCash, prepay.Account)
			assert.Equal(t, FundKindPrepay, prepay.Kind)
			assert.EqualValues(t, tc.purchased-tc.repaid, prepay.QuotaDelta)
			assert.Equal(t, tc.paidFen-tc.repaidFen, prepay.CashFen)
			assert.LessOrEqual(t, len(prepay.RefId), 64)
			if tc.repaid > 0 {
				require.Len(t, entries, 2)
				ar := entries[1]
				assert.Equal(t, FundAccountCredit, ar.Account)
				assert.Equal(t, FundKindARSettle, ar.Kind)
				assert.EqualValues(t, -tc.repaid, ar.QuotaDelta)
				assert.Equal(t, tc.repaidFen, ar.CashFen)
				assert.LessOrEqual(t, len(ar.RefId), 64)
				assert.True(t, strings.HasSuffix(ar.RefId, ":ar"))
			} else {
				assert.Len(t, entries, 1)
			}
			var logs []Log
			require.NoError(t, LOG_DB.Where("user_id = ? AND type = ?", u.Id, LogTypeTopup).Find(&logs).Error)
			require.Len(t, logs, 1)
			assert.Equal(t, tc.repaid > 0, strings.Contains(logs[0].Content, "credit repaid"))
		})
	}
}

func TestCashInflowRollsBackWhenCreditEntryConflicts(t *testing.T) {
	truncateTables(t)
	u := createReserveTestUser(t, 0)
	require.NoError(t, DB.Model(&u).Update("credit_used", 3).Error)
	order := TopUp{UserId: u.Id, TradeNo: "cash-conflict", Amount: 10, Money: 1, PaymentProvider: PaymentProviderEpay, Status: common.TopUpStatusPending}
	require.NoError(t, order.Insert())
	require.NoError(t, DB.Create(&FundEntry{RefType: FundRefTopUp, RefId: order.TradeNo + ":ar"}).Error)
	_, err := RechargeEpay(order.TradeNo, "alipay", "")
	require.Error(t, err)
	assert.Equal(t, common.TopUpStatusPending, GetTopUpByTradeNo(order.TradeNo).Status)
	require.NoError(t, DB.First(&u, u.Id).Error)
	assert.Zero(t, u.Quota)
	assert.Equal(t, 3, u.CreditUsed)
	assert.Zero(t, u.CreditSettled)
	var count int64
	require.NoError(t, DB.Model(&FundEntry{}).Where("ref_type = ?", FundRefTopUp).Count(&count).Error)
	assert.EqualValues(t, 1, count)
}

// Existing orders store quota in different units by provider. Callback and
// manual completion must grant the same quota whichever arrives first.
func TestCashInflowUsesNativeOrderUnits(t *testing.T) {
	original := common.QuotaPerUnit
	common.QuotaPerUnit = 10
	t.Cleanup(func() { common.QuotaPerUnit = original })
	for _, tc := range []struct {
		provider string
		quota    int
		callback func(string) error
	}{
		{PaymentProviderStripe, 15, func(ref string) error { return Recharge(ref, "cus-1", "") }},
		{PaymentProviderCreem, 40, func(ref string) error { return RechargeCreem(ref, "", "", "") }},
		{PaymentProviderWaffo, 400, func(ref string) error { return RechargeWaffo(ref, "") }},
		{PaymentProviderWaffoPancake, 400, RechargeWaffoPancake},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			for _, manual := range []bool{false, true} {
				name := "callback-first"
				if manual {
					name = "manual-first"
				}
				t.Run(name, func(t *testing.T) {
					truncateTables(t)
					u := createReserveTestUser(t, 0)
					require.NoError(t, DB.Model(&u).Update("credit_used", 5).Error)
					order := TopUp{UserId: u.Id, TradeNo: tc.provider + "-" + name, Amount: 40, Money: 1.5, PaymentProvider: tc.provider, Status: common.TopUpStatusPending}
					require.NoError(t, order.Insert())
					if manual {
						require.NoError(t, ManualCompleteTopUp(order.TradeNo, ""))
					}
					require.NoError(t, tc.callback(order.TradeNo))
					require.NoError(t, ManualCompleteTopUp(order.TradeNo, ""))
					require.NoError(t, DB.First(&u, u.Id).Error)
					assert.Equal(t, tc.quota-5, u.Quota)
					assert.Zero(t, u.CreditUsed)
					assert.Equal(t, 5, u.CreditSettled)
					var entries []FundEntry
					require.NoError(t, DB.Where("user_id = ?", u.Id).Order("id").Find(&entries).Error)
					require.Len(t, entries, 2)
					assert.EqualValues(t, tc.quota-5, entries[0].QuotaDelta)
					assert.EqualValues(t, -5, entries[1].QuotaDelta)
					assert.Zero(t, entries[0].CashFen)
					assert.Zero(t, entries[1].CashFen)
				})
			}
		})
	}
}
