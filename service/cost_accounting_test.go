package service

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type codexSubscriptionTestTransport struct {
	body string
}

func (transport *codexSubscriptionTestTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(transport.body))}, nil
}

// fakeCodexSubscriptionJWT builds an unsigned test id_token whose ChatGPT
// auth claim carries the given subscription fields.
func fakeCodexSubscriptionJWT(t *testing.T, auth map[string]any) string {
	t.Helper()
	payload, err := common.Marshal(map[string]any{codexJWTClaimPath: auth})
	require.NoError(t, err)
	return "e30." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestExtractCodexSubscriptionFromJWT(t *testing.T) {
	sub, ok := ExtractCodexSubscriptionFromJWT(fakeCodexSubscriptionJWT(t, map[string]any{
		"chatgpt_plan_type":                 "pro",
		"chatgpt_subscription_active_start": "2026-10-05T08:00:00+00:00",
		"chatgpt_subscription_active_until": float64(1794000000),
	}))
	require.True(t, ok)
	assert.Equal(t, "pro", sub.PlanType)
	assert.Equal(t, time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC).Unix(), *sub.ActiveStart)
	assert.Equal(t, int64(1794000000), *sub.ActiveUntil)

	sub, ok = ExtractCodexSubscriptionFromJWT(fakeCodexSubscriptionJWT(t, map[string]any{"chatgpt_plan_type": "plus"}))
	require.True(t, ok)
	assert.Nil(t, sub.ActiveStart, "missing dates stay unknown")
	assert.Nil(t, sub.ActiveUntil)

	_, ok = ExtractCodexSubscriptionFromJWT(fakeCodexSubscriptionJWT(t, map[string]any{"chatgpt_account_id": "acct", "chatgpt_subscription_active_until": "soon"}))
	assert.False(t, ok, "no usable subscription field")
	_, ok = ExtractCodexSubscriptionFromJWT("not-a-jwt")
	assert.False(t, ok)
}

// The subscription window follows the account: saving reads it, a refresh
// after renewal moves the end date, and an id_token without dates keeps the
// stored window. Manual cost dates are separate columns and never touched.
func TestCodexSubscriptionWindowFollowsRefresh(t *testing.T) {
	until1 := time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)
	until2 := until1.AddDate(0, 1, 0)
	idToken := fakeCodexSubscriptionJWT(t, map[string]any{
		"chatgpt_plan_type":                 "plus",
		"chatgpt_subscription_active_start": "2026-10-05T00:00:00Z",
		"chatgpt_subscription_active_until": until1.Format(time.RFC3339),
	})
	key, err := common.Marshal(CodexOAuthKey{AccessToken: "a", RefreshToken: "refresh-sub", IDToken: idToken, Expired: time.Now().Add(-time.Minute).Format(time.RFC3339)})
	require.NoError(t, err)
	manualFrom := int64(1700000000)
	require.NoError(t, model.DB.AutoMigrate(&model.QuotaData{}))
	require.NoError(t, model.DB.Create(&model.Channel{Id: 9320, Type: constant.ChannelTypeCodex, Name: "codex-sub", Key: string(key), Status: common.ChannelStatusEnabled, CostEffectiveFrom: &manualFrom}).Error)
	t.Cleanup(func() { model.DB.Delete(&model.Channel{}, 9320) })
	// October's amortized fixed cost, read from the automatic start date.
	octoberCost := func() int64 {
		t.Helper()
		summary, err := model.GetCostSummary(time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local).Unix(), time.Date(2026, 11, 1, 0, 0, 0, 0, time.Local).Unix()-1, "", model.CostDimensionChannel)
		require.NoError(t, err)
		for _, info := range summary.FixedChannels {
			if info.ChannelID == 9320 {
				return info.CostQuota
			}
		}
		return 0
	}

	SyncCodexChannelSubscription(9320)
	var ch model.Channel
	require.NoError(t, model.DB.First(&ch, 9320).Error)
	assert.Equal(t, "plus", ch.SubscriptionPlanType)
	assert.Equal(t, until1.Unix(), *ch.SubscriptionActiveUntil)
	require.NotNil(t, ch.SubscriptionSyncedAt)
	from, fromAuto, to, toAuto := ch.FixedCostWindow()
	assert.Equal(t, manualFrom, *from, "a manual start date wins over the subscription")
	assert.False(t, fromAuto)
	assert.Equal(t, until1.Unix(), *to)
	assert.True(t, toAuto)
	require.NoError(t, model.DB.Model(&model.Channel{}).Where("id = ?", 9320).Updates(map[string]any{"cost_effective_from": nil, "monthly_cost_usd": 310}).Error)
	before := octoberCost()
	require.Positive(t, before, "October is inside the subscription that started 10-05")

	// The renewed token reports the start of the new billing period.
	renewed := fakeCodexSubscriptionJWT(t, map[string]any{"chatgpt_plan_type": "plus", "chatgpt_subscription_active_start": until1.Format(time.RFC3339), "chatgpt_subscription_active_until": until2.Format(time.RFC3339)})
	transport := &codexSubscriptionTestTransport{
		body: `{"access_token":"new-access","refresh_token":"refresh-sub-2","id_token":"` + renewed + `","expires_in":3600}`,
	}
	originalClient := httpClient
	httpClient = &http.Client{Transport: transport}
	t.Cleanup(func() { httpClient = originalClient })

	_, _, err = RefreshCodexChannelCredential(context.Background(), 9320, CodexCredentialRefreshOptions{})
	require.NoError(t, err)
	require.NoError(t, model.DB.First(&ch, 9320).Error)
	assert.Equal(t, until2.Unix(), *ch.SubscriptionActiveUntil, "renewal extends the window")
	assert.Equal(t, time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC).Unix(), *ch.SubscriptionActiveStart, "the automatic start never moves later")
	assert.Equal(t, before, octoberCost(), "a refresh does not change past months")

	transport.body = `{"access_token":"newer-access","refresh_token":"refresh-sub-3","id_token":"` + fakeCodexSubscriptionJWT(t, map[string]any{"chatgpt_account_id": "acct"}) + `","expires_in":3600}`
	_, _, err = RefreshCodexChannelCredential(context.Background(), 9320, CodexCredentialRefreshOptions{})
	require.NoError(t, err)
	require.NoError(t, model.DB.First(&ch, 9320).Error)
	assert.Equal(t, until2.Unix(), *ch.SubscriptionActiveUntil, "a token without dates keeps the stored window")
}
