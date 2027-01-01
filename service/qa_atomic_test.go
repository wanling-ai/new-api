package service

import (
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"net/http/httptest"
	"testing"
)

func TestQAAtomicWallet(t *testing.T) {
	truncate(t)
	const id = 9656
	seedUser(t, id, 100)
	seedToken(t, id, id, "test-atomic", 1000)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/chat/completions", nil)
	c.Set("token_quota", 1000)
	info := &relaycommon.RelayInfo{UserId: id, TokenId: id, TokenKey: "test-atomic"}
	info.UserSetting.BillingPreference = "wallet_only"
	s, e := NewBillingSession(c, info, 30)
	require.Nil(t, e)
	require.Equal(t, 70, getUserQuota(t, id))
	require.Equal(t, 970, getTokenRemainQuota(t, id))
	require.NoError(t, model.DB.Exec("CREATE TRIGGER qa_token BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT,'QA token failure'); END").Error)
	t.Cleanup(func() { model.DB.Exec("DROP TRIGGER IF EXISTS qa_token") })
	err := s.Settle(50)
	t.Logf("failure=%v wallet=%d token=%d", err, getUserQuota(t, id), getTokenRemainQuota(t, id))
	require.Error(t, err)
	require.Equal(t, 70, getUserQuota(t, id))
	require.Equal(t, 970, getTokenRemainQuota(t, id))
	require.Error(t, s.Settle(51))
	require.NoError(t, model.DB.Exec("DROP TRIGGER qa_token").Error)
	retry := s.Settle(50)
	t.Logf("retry=%v wallet=%d token=%d", retry, getUserQuota(t, id), getTokenRemainQuota(t, id))
	require.NoError(t, retry)
	require.NoError(t, s.Settle(50))
	require.Equal(t, 50, getUserQuota(t, id))
	require.Equal(t, 950, getTokenRemainQuota(t, id))
}

func TestQAAtomicCreditAndBill(t *testing.T) {
	truncate(t)
	const id = 9657
	seedUser(t, id, 10)
	seedToken(t, id, id, "atomic-credit", 1000)
	require.NoError(t, model.SetUserCreditLimit(id, 100))
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	c.Set("token_quota", 1000)
	info := &relaycommon.RelayInfo{UserId: id, TokenId: id, TokenKey: "atomic-credit"}
	info.UserSetting.BillingPreference = "wallet_only"
	session, e := NewBillingSession(c, info, 30)
	require.Nil(t, e)
	info.Billing = session
	require.NoError(t, model.DB.Exec("CREATE TRIGGER qa_credit BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT,'token failure'); END").Error)
	t.Cleanup(func() { model.DB.Exec("DROP TRIGGER IF EXISTS qa_credit") })
	usage := model.CustomerBillUsage{Reference: "credit-atomic", ModelName: "local", InputTokens: 5}
	check := func(cash, credit, remain int, events int64) {
		user, err := model.GetUserCreditBalance(id)
		require.NoError(t, err)
		require.Equal(t, cash, user.Quota)
		require.Equal(t, credit, user.CreditUsed)
		require.Equal(t, remain, getTokenRemainQuota(t, id))
		var count int64
		require.NoError(t, model.DB.Model(&model.CustomerBillEvent{}).Where("user_id = ? AND reference = ?", id, usage.Reference).Count(&count).Error)
		require.Equal(t, events, count)
	}
	require.Error(t, SettleBilling(c, info, 50, usage))
	check(-20, 0, 970, 0)
	require.NoError(t, model.DB.Exec("DROP TRIGGER qa_credit").Error)
	for range 2 {
		require.NoError(t, SettleBilling(c, info, 50, usage))
		check(0, 40, 950, 1)
	}
}

func TestQAAtomicHardCreditCeiling(t *testing.T) {
	truncate(t)
	ctx, info := openCreditTestSession(t, 30)
	other, err := model.TryReserveUserQuota(info.UserId, 50)
	require.NoError(t, err)
	require.True(t, other)
	require.ErrorIs(t, model.ReserveDeliveredUserQuota(info.UserId, 21), model.ErrLegacyQuotaInsufficient)
	fact := model.CustomerBillUsage{Reference: "overlap-cap"}
	require.NoError(t, model.DB.Exec("CREATE TRIGGER capped_write BEFORE UPDATE ON tokens BEGIN SELECT RAISE(ABORT,'rollback capped charge'); END").Error)
	t.Cleanup(func() { model.DB.Exec("DROP TRIGGER IF EXISTS capped_write") })
	require.Error(t, SettleBilling(ctx, info, 130, fact))
	require.Equal(t, 220, getTokenRemainQuota(t, info.TokenId))
	require.NoError(t, model.DB.Exec("DROP TRIGGER capped_write").Error)
	for range 2 {
		require.NoError(t, SettleBilling(ctx, info, 130, fact))
	}
	require.Equal(t, 80, info.UncollectedQuota)
	require.Equal(t, 200, getTokenRemainQuota(t, info.TokenId))
	var event model.CustomerBillEvent
	require.NoError(t, model.DB.Where("user_id=? AND reference=?", info.UserId, fact.Reference).Take(&event).Error)
	require.EqualValues(t, 50, event.Quota)
	require.Zero(t, event.WalletDebtQuota)
	_, err = model.SettleWalletQuota(info.UserId, 50, 50)
	require.NoError(t, err)
	var u model.User
	require.NoError(t, model.DB.First(&u, info.UserId).Error)
	require.Zero(t, u.Quota)
	require.Zero(t, u.WalletReservedQuota)
	require.Equal(t, 100, u.CreditUsed)
}
