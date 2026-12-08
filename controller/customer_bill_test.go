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
	"github.com/gin-gonic/gin"
	"github.com/ledongthuc/pdf"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCustomerBillDatesIncludeTheSelectedEndDay(t *testing.T) {
	period, err := parseCustomerBillPeriod(customerBillRequest{StartDate: "2026-01-15", EndDate: "2026-02-14", DueDate: "2026-03-16"})
	require.NoError(t, err)
	require.Equal(t, "2026-01-14T16:00:00Z", time.Unix(period.Start, 0).UTC().Format(time.RFC3339))
	require.Equal(t, "2026-02-14T16:00:00Z", time.Unix(period.End, 0).UTC().Format(time.RFC3339))
	require.Equal(t, "2026-03-16T16:00:00Z", time.Unix(period.Due, 0).UTC().Format(time.RFC3339))
}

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

func TestCustomerBillExportUsesIssuedDetailsAndExcludesOtherUsers(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.FundEntry{}, &model.CustomerBill{}, &model.CustomerBillEvent{}, &model.CustomerBillAllocation{}))
	users := []model.User{{Username: "bill-customer", AffCode: "bill-a", CreditLimit: 50}, {Username: "other-customer", AffCode: "bill-b", Quota: 50}}
	require.NoError(t, db.Create(&users).Error)
	start := time.Now().Add(-48 * time.Hour).Unix()
	for _, user := range users {
		require.NoError(t, db.Model(&user).UpdateColumn("customer_billing_started_at", start).Error)
		_, err := model.SettleWalletQuota(user.Id, 0, 30, model.CustomerBillUsage{
			Reference: "request", ModelName: "=sample-model", TokenID: 42, InputTokens: 14, OccurredAt: start,
		})
		require.NoError(t, err)
	}
	issued, err := model.IssueCustomerBill(users[0].Id, common.RoleRootUser, 1, model.CustomerBillPeriod{Start: start, End: start + 86400, Due: start + 86400*30})
	require.NoError(t, err)
	releaseLog, acquired, err := service.AcquireLogExportLock(1)
	require.NoError(t, err)
	require.True(t, acquired)
	t.Cleanup(releaseLog)
	request := func(userID int, query string, handler gin.HandlerFunc) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest("GET", "/?"+query, nil)
		c.Set("role", common.RoleRootUser)
		c.Set("id", 1)
		c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(userID)}, {Key: "bill_id", Value: strconv.Itoa(issued.Id)}}
		handler(c)
		return recorder
	}
	statement := request(users[0].Id, "language=zh", ExportCustomerBill)
	require.Equal(t, "application/pdf", statement.Header().Get("Content-Type"))
	require.Contains(t, statement.Header().Get("Content-Disposition"), issued.Number+".pdf")
	reader, err := pdf.NewReader(bytes.NewReader(statement.Body.Bytes()), int64(statement.Body.Len()))
	require.NoError(t, err)
	require.Equal(t, 1, reader.NumPage())
	content, err := reader.Page(1).GetPlainText(nil)
	require.NoError(t, err)
	require.Contains(t, content, issued.Number)
	require.Contains(t, content, "模型服务账单")
	require.Contains(t, content, "=sample-model")
	require.Contains(t, content, "bill-customer")
	require.NotContains(t, content, "账号 #")
	require.NotContains(t, content, "消费和授信额度以出账时为准")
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

	// A receipt against credit with missing usage cannot safely be allocated.
	require.NoError(t, db.Model(&users[0]).UpdateColumn("credit_used", 40).Error)
	_, err = model.RecordAdminCashPrepay(model.FundEntry{UserId: users[0].Id, RefId: "bill-pending", QuotaDelta: 20}, common.RoleRootUser)
	require.NoError(t, err)
	detail := request(users[0].Id, "", GetCustomerBill)
	require.True(t, gjson.Get(detail.Body.String(), "data.payments_pending").Bool(), detail.Body.String())
	list := request(users[0].Id, "", ListCustomerBills)
	require.True(t, gjson.Get(list.Body.String(), "data.items.0.payments_pending").Bool(), list.Body.String())
}
