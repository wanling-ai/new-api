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
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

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

func TestCreditSettlementSeparatesPendingRequests(t *testing.T) {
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
	require.Zero(t, balance.WalletReserved)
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
	require.Equal(t, 7, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 30, balance.WalletReserved)

	require.NoError(t, model.DB.Exec("DROP TRIGGER test_fail_credit_posting").Error)
	require.NoError(t, session.Settle(35))
	require.NoError(t, session.Settle(35))
	balance, err = model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Zero(t, balance.Quota)
	require.Equal(t, 28, balance.CreditUsed)
	require.Zero(t, balance.WalletReserved)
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
	require.Equal(t, 10, balance.Quota)
	require.Zero(t, balance.CreditUsed)
	require.Equal(t, 30, balance.CreditSettled)
	require.Equal(t, 50, balance.WalletReserved)

	record := makeTask(userID, 0, 25, 0, BillingSourceWallet, 0)
	require.NoError(t, task.InsertCreditTask(t.Context(), record))
	require.NoError(t, task.Settle(25))
	require.Equal(t, 15, record.PrivateData.CreditConsumed)
	balance, err = model.GetUserCreditBalance(userID)
	require.NoError(t, err)
	require.Zero(t, balance.WalletReserved)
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
	require.NoError(t, session.InsertCreditTask(t.Context(), record))
	require.Equal(t, 130, getTokenRemainQuota(t, info.TokenId))

	require.NoError(t, SettleBilling(c, info, 120))
	require.Equal(t, 130, getTokenRemainQuota(t, info.TokenId))
	require.True(t, RefundTaskQuota(t.Context(), record, "failed"))
	require.Equal(t, 250, getTokenRemainQuota(t, info.TokenId))
}

func TestTimedOutCreditTaskKeepsRefundRetryable(t *testing.T) {
	truncate(t)
	const userID = 9543
	seedUser(t, userID, 0)
	require.NoError(t, model.SetUserCreditLimit(userID, 100))
	credit, err := model.ChargeLegacyWallet(userID, 30)
	require.NoError(t, err)
	require.Equal(t, 30, credit)
	oldTimeout := constant.TaskTimeoutMinutes
	constant.TaskTimeoutMinutes = 2
	t.Cleanup(func() { constant.TaskTimeoutMinutes = oldTimeout })

	task := makeTask(userID, 0, 30, 0, BillingSourceWallet, 0)
	task.TaskID = "retry-timeout-refund"
	task.Status = model.TaskStatusInProgress
	task.SubmitTime = time.Now().Add(-3 * time.Minute).Unix()
	task.PrivateData.CreditConsumed = credit
	require.NoError(t, model.DB.Create(task).Error)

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
