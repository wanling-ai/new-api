package service

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestWalletPrechargeRejectsSecondRequestAboveTrustThreshold(t *testing.T) {
	settings := operation_setting.GetQuotaSetting()
	previous := settings.TrustQuotaUSD
	settings.TrustQuotaUSD = 10 / common.QuotaPerUnit
	t.Cleanup(func() { settings.TrustQuotaUSD = previous })

	for _, tc := range []struct {
		name         string
		cash, credit int
		unlimited    bool
	}{
		{name: "prepaid wallet", cash: 100},
		{name: "credit wallet with unlimited token", cash: 60, credit: 40, unlimited: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			truncate(t)
			const userID, tokenID = 9545, 9545
			const estimate = 60
			seedUser(t, userID, tc.cash)
			seedToken(t, tokenID, userID, "trust-quota-regression", 1000)
			require.NoError(t, model.SetUserCreditLimit(userID, tc.credit))

			start := func() (*BillingSession, *types.NewAPIError) {
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
				c.Set("token_quota", 1000)
				info := &relaycommon.RelayInfo{UserId: userID, TokenId: tokenID, TokenKey: "trust-quota-regression", TokenUnlimited: tc.unlimited}
				info.UserSetting.BillingPreference = "wallet_only"
				return NewBillingSession(c, info, estimate)
			}
			first, firstErr := start()
			require.Nil(t, firstErr)
			_, secondErr := start()
			require.NotNil(t, secondErr, "the first wallet debit must count before the first request settles")
			require.Equal(t, types.ErrorCodeInsufficientUserQuota, secondErr.GetErrorCode())
			require.Equal(t, estimate, first.GetPreConsumedQuota())
			require.Equal(t, tc.cash-estimate, getUserQuota(t, userID))
			require.Equal(t, 1000-estimate, getTokenRemainQuota(t, tokenID))
			require.NoError(t, first.Settle(estimate))
			require.Equal(t, 1000-estimate, getTokenRemainQuota(t, tokenID))
		})
	}
}

func creditSession(t *testing.T, userID, amount int) (*gin.Context, *BillingSession) {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	info := &relaycommon.RelayInfo{UserId: userID, IsPlayground: true}
	info.UserSetting.BillingPreference = "wallet_only"
	session, apiErr := NewBillingSession(c, info, amount)
	require.Nil(t, apiErr)
	return c, session
}

func TestCustomerBillRecordsCompletedWalletSettlementOnceWhenEstimateMatches(t *testing.T) {
	truncate(t)
	const userID = 9547
	seedUser(t, userID, 30)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))
	c, session := creditSession(t, userID, 70)
	c.Set(common.RequestIdKey, "statement-actual-equals-estimate")
	info := session.relayInfo
	info.OriginModelName = "test-model"
	info.Billing = session
	for range 2 {
		require.NoError(t, SettleBilling(c, info, 70))
	}
	var events []model.CustomerBillEvent
	require.NoError(t, model.DB.Where("user_id = ? AND period_at > 0", userID).Find(&events).Error)
	require.Len(t, events, 1)
	require.Equal(t, "test-model", events[0].ModelName)
	require.Equal(t, "statement-actual-equals-estimate", events[0].Reference)
	require.EqualValues(t, 70, events[0].Quota)
	require.EqualValues(t, 40, events[0].CreditQuota)
}

func TestCreditSettlementUsesCashWhileAnotherRequestIsPending(t *testing.T) {
	truncate(t)
	const userID = 9541
	seedUser(t, userID, 50)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))

	_, completed := creditSession(t, userID, 40)
	c, failed := creditSession(t, userID, 30)
	require.NoError(t, completed.Settle(40))
	require.NoError(t, failed.RefundAndWait(c))

	balance, err := model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Equal(t, 10, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Zero(t, completed.relayInfo.CreditConsumed)
}

func TestCreditSettlementCanRetryAfterPostingFailure(t *testing.T) {
	truncate(t)
	const userID = 9542
	seedUser(t, userID, 7)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))
	_, session := creditSession(t, userID, 30)

	require.NoError(t, model.DB.Exec(`CREATE TRIGGER test_fail_credit_posting BEFORE UPDATE OF credit_used ON users
		WHEN NEW.credit_used > OLD.credit_used BEGIN SELECT RAISE(ABORT, 'credit posting failed'); END`).Error)
	t.Cleanup(func() { model.DB.Exec("DROP TRIGGER IF EXISTS test_fail_credit_posting") })
	require.Error(t, session.Settle(35))
	balance, err := model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Equal(t, -23, balance.Quota)
	require.Zero(t, balance.CreditUsed)

	require.NoError(t, model.DB.Exec("DROP TRIGGER test_fail_credit_posting").Error)
	require.NoError(t, session.Settle(35))
	require.NoError(t, session.Settle(35))
	balance, err = model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Zero(t, balance.Quota)
	require.Equal(t, 28, balance.CreditUsed)
	require.Equal(t, 28, session.relayInfo.CreditConsumed)
}

func TestCreditTopUpRepaysOnlySettledDebtDuringReservation(t *testing.T) {
	truncate(t)
	const userID = 9544
	seedUser(t, userID, 0)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))
	credit, err := model.ChargeLegacyWallet(userID, 30)
	require.NoError(t, err)
	require.Equal(t, 30, credit)
	_, task := creditSession(t, userID, 50)
	order := model.TopUp{UserId: userID, TradeNo: "reservation-topup", PaymentProvider: model.PaymentProviderCreem,
		Amount: 40, Status: common.TopUpStatusPending}
	require.NoError(t, order.Insert())
	require.NoError(t, model.ManualCompleteTopUp(order.TradeNo, ""))

	balance, err := model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Equal(t, -40, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 30, balance.CreditSettled)

	record := makeTask(userID, 0, 25, 0, BillingSourceWallet, 0)
	require.NoError(t, task.InsertWalletTask(t.Context(), record))
	require.NoError(t, task.Settle(25))
	require.Equal(t, 15, record.PrivateData.CreditConsumed)
	balance, err = model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Equal(t, 15, balance.CreditUsed)
	require.Zero(t, balance.Quota)

	require.True(t, RefundTaskQuota(t.Context(), record, "failed"))
	balance, err = model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 10, balance.Quota)
	require.Equal(t, 30, balance.CreditSettled)
}

func TestCreditTaskPublishesOnlyAfterTokenDeltaIsCharged(t *testing.T) {
	truncate(t)
	c, info := openCreditTestSession(t, 80)
	session := info.Billing.(*BillingSession)
	record := makeTask(info.UserId, info.ChannelId, 120, info.TokenId, BillingSourceWallet, 0)
	require.NoError(t, session.InsertWalletTask(t.Context(), record))
	require.Equal(t, 100, record.Quota)
	require.Equal(t, 20, info.UncollectedQuota)
	require.Equal(t, 150, getTokenRemainQuota(t, info.TokenId))
	require.NoError(t, SettleBilling(c, info, 120))
	require.Equal(t, 150, getTokenRemainQuota(t, info.TokenId))
	require.True(t, RefundTaskQuota(t.Context(), record, "failed"))
	require.Equal(t, 250, getTokenRemainQuota(t, info.TokenId))
}

func TestTimedOutCreditTaskKeepsRefundRetryable(t *testing.T) {
	truncate(t)
	const userID = 9543
	seedUser(t, userID, 0)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))
	oldTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 2
	t.Cleanup(func() { constant.TaskTimeoutMinutes = oldTimeout })

	task := makeTask(userID, 0, 30, 0, BillingSourceWallet, 0)
	task.TaskID = "retry-timeout-refund"
	task.Status = model.TaskStatusInProgress
	task.SubmitTime = time.Now().Add(-3 * time.Minute).Unix()
	require.NoError(t, task.InsertWithWalletSettlement(t.Context(), 0, 0, ""))
	require.Equal(t, 30, task.PrivateData.CreditConsumed)

	require.NoError(t, model.DB.Exec(`CREATE TRIGGER test_fail_credit_refund BEFORE UPDATE OF credit_used ON users
		WHEN NEW.credit_used < OLD.credit_used BEGIN SELECT RAISE(ABORT, 'credit refund failed'); END`).Error)
	t.Cleanup(func() { model.DB.Exec("DROP TRIGGER IF EXISTS test_fail_credit_refund") })
	sweepTimedOutTasks(context.Background())
	require.NoError(t, model.DB.First(task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusInProgress, task.Status)
	require.Equal(t, 30, task.Quota)

	require.NoError(t, model.DB.Exec("DROP TRIGGER test_fail_credit_refund").Error)
	sweepTimedOutTasks(context.Background())
	sweepTimedOutTasks(context.Background())
	require.NoError(t, model.DB.First(task, task.ID).Error)
	require.EqualValues(t, model.TaskStatusFailure, task.Status)
	require.Zero(t, task.Quota)
	balance, err := model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Zero(t, balance.CreditUsed)
	require.Zero(t, balance.Quota)
	require.EqualValues(t, 1, countLogs(t))
}
