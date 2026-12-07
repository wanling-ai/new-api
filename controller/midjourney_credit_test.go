package controller

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/stretchr/testify/require"
)

func TestMidjourneyPollingRetriesFailedCreditRefund(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Channel{}, &model.Midjourney{}, &model.Token{}))
	service.InitHttpClient()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mj/task/list-by-condition" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"mj-1","status":"FAILURE","progress":"100%","failReason":"failed"}]`))
	}))
	defer upstream.Close()
	channel := model.Channel{Name: "mj-refund-retry", BaseURL: &upstream.URL}
	require.NoError(t, db.Create(&channel).Error)
	user := model.User{Username: "mj-enterprise", CreditLimit: 100, CreditUsed: 30}
	require.NoError(t, db.Create(&user).Error)
	task := model.Midjourney{MjId: "mj-1", UserId: user.Id, Quota: 30, ChannelId: channel.Id,
		CreditConsumed: 30, Status: "IN_PROGRESS", Progress: "50%", SubmitTime: time.Now().UnixMilli()}
	require.NoError(t, db.Create(&task).Error)

	require.NoError(t, db.Exec(`CREATE TRIGGER test_mj_refund_failure BEFORE UPDATE OF credit_used ON users
		WHEN NEW.credit_used < OLD.credit_used BEGIN SELECT RAISE(ABORT, 'midjourney refund failed'); END`).Error)
	runMidjourneyTaskUpdateOnce(t.Context(), nil)
	require.NoError(t, db.First(&task, task.Id).Error)
	require.Equal(t, "50%", task.Progress)
	require.Equal(t, 30, task.Quota)

	require.NoError(t, db.Exec("DROP TRIGGER test_mj_refund_failure").Error)
	runMidjourneyTaskUpdateOnce(t.Context(), nil)
	runMidjourneyTaskUpdateOnce(t.Context(), nil)
	require.NoError(t, db.First(&task, task.Id).Error)
	require.Equal(t, "FAILURE", task.Status)
	require.Zero(t, task.Quota)
	require.NoError(t, db.First(&user, user.Id).Error)
	require.Zero(t, user.CreditUsed)
	require.Zero(t, user.Quota)
}
