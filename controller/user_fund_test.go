package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Ported from reputationly/new-api's TestHandleFundOperation_PrepayAppliesCreditAndRoundsCashSplit.
func TestManageUserPrepayAppliesCreditAndRoundsCashSplit(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.FundEntry{}))
	admin := createQuotaTestOperator(t, db, common.RoleRootUser)
	user := model.User{Id: 7, Username: "cash-customer", Role: common.RoleCommonUser,
		CreditLimit: 5000, CreditUsed: 3000, AffCode: "offline-credit"}
	require.NoError(t, db.Create(&user).Error)
	const body = `{"id":7,"action":"fund_op","op":"prepay","value":10000,"cash_fen":505,"ref":" PAY-123 ","remark":"Offline contract"}`
	assert.Contains(t, performManageUserRequest(t, body).Body.String(), `"success":true`)

	var balance model.User
	require.NoError(t, db.First(&balance, user.Id).Error)
	assert.Equal(t, 7000, balance.Quota)
	assert.Zero(t, balance.CreditUsed)
	assert.Equal(t, 3000, balance.CreditSettled)

	var entries []model.FundEntry
	require.NoError(t, db.Order("id").Find(&entries).Error)
	require.Len(t, entries, 2)
	assert.Equal(t, model.FundKindPrepay, entries[0].Kind)
	assert.Equal(t, model.FundKindARSettle, entries[1].Kind)
	assert.Equal(t, entries[0].RefId+":ar", entries[1].RefId)
	assert.EqualValues(t, 353, entries[0].CashFen)
	assert.EqualValues(t, 152, entries[1].CashFen)
	assert.EqualValues(t, 7000, entries[0].QuotaDelta)
	assert.EqualValues(t, -3000, entries[1].QuotaDelta)
	for _, entry := range entries {
		assert.Equal(t, "admin_cash", entry.Source)
		assert.Equal(t, admin.Id, entry.OperatorId)
		assert.Equal(t, "PAY-123 | Offline contract", entry.Remark)
	}
	var log model.Log
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeTopup).First(&log).Error)
	assert.Contains(t, log.Content, "credit repaid")
	var audit model.AuditLog
	require.NoError(t, model.LOG_DB.Where("user_id = ? AND action = ?", admin.Id, "user.manage").First(&audit).Error)
	assert.Contains(t, audit.Other.Op.Params, "ref")
	assert.Contains(t, audit.Content, "(ID: 7)")

	// A bank receipt identifies one payment even if the operator retries
	// with different case or submits it for a different customer.
	other := model.User{Id: 8, Username: "other-customer", Role: common.RoleCommonUser, AffCode: "offline-other"}
	require.NoError(t, db.Create(&other).Error)
	retry := strings.Replace(strings.Replace(body, "PAY-123", "pay-123", 1), `"id":7`, `"id":8`, 1)
	response := performManageUserRequest(t, retry)
	assert.Contains(t, response.Body.String(), `"success":false`)
	assert.Contains(t, response.Body.String(), "payment reference has already been recorded")
	require.NoError(t, db.First(&other, other.Id).Error)
	assert.Zero(t, other.Quota)
	var count int64
	require.NoError(t, db.Model(&model.FundEntry{}).Count(&count).Error)
	assert.EqualValues(t, 2, count)
}

func TestManageUserPrepayRequiresPositiveAmountsReferenceAndAdmin(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.FundEntry{}))
	admin := createQuotaTestOperator(t, db, common.RoleAdminUser)
	user := model.User{Id: 7, Username: "cash-customer", Role: common.RoleCommonUser, AffCode: "offline-cash"}
	require.NoError(t, db.Create(&user).Error)
	const valid = `{"id":7,"action":"fund_op","op":"prepay","value":10000,"cash_fen":505,"ref":"PAY-124"}`
	submit := func(actorID, role int, body string) string {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(body))
		c.Set("id", actorID)
		c.Set("role", role)
		ManageUser(c)
		return recorder.Body.String()
	}
	assert.Contains(t, submit(user.Id, common.RoleCommonUser, valid), `"success":false`)
	for _, target := range []struct {
		name, field string
	}{
		{"missing", ""},
		{"zero", `"id":0,`},
		{"null", `"id":null,`},
		{"negative", `"id":-1,`},
		{"unknown", `"id":7000,`},
	} {
		body := strings.Replace(valid, `"id":7,`, target.field, 1)
		body = strings.Replace(body, "PAY-124", "PAY-"+target.name, 1)
		assert.Contains(t, submit(admin.Id, admin.Role, body), "User does not exist", target.name)
	}
	for _, invalid := range []string{
		strings.Replace(valid, "10000", "0", 1),
		strings.Replace(valid, "505", "0", 1),
		strings.Replace(valid, "PAY-124", " ", 1),
		strings.Replace(valid, "prepay", "gift", 1),
	} {
		assert.Contains(t, submit(admin.Id, admin.Role, invalid), `"success":false`)
	}
	var count int64
	require.NoError(t, db.Model(&model.FundEntry{}).Count(&count).Error)
	assert.Zero(t, count)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Zero(t, user.Quota)

	assert.Contains(t, submit(admin.Id, admin.Role, valid), `"success":true`)
	require.NoError(t, db.First(&user, user.Id).Error)
	assert.Equal(t, 10000, user.Quota)
	var entry model.FundEntry
	require.NoError(t, db.First(&entry).Error)
	assert.Equal(t, admin.Id, entry.OperatorId)
	assert.EqualValues(t, 505, entry.CashFen)
}

func TestManageUserPrepayChecksTargetRoleInTransaction(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.FundEntry{}))
	admin := createQuotaTestOperator(t, db, common.RoleAdminUser)
	target := model.User{Id: 7, Username: "peer-admin", Role: common.RoleAdminUser, AffCode: "offline-peer"}
	require.NoError(t, db.Create(&target).Error)
	entry := model.FundEntry{
		UserId: target.Id, QuotaDelta: 10000, CashFen: 505,
		RefId: "PAY-PEER", OperatorId: admin.Id,
	}
	_, err := model.RecordAdminCashPrepay(entry, admin.Role)
	require.ErrorIs(t, err, model.ErrUserQuotaPermission)
	require.NoError(t, db.First(&target, target.Id).Error)
	assert.Zero(t, target.Quota)
	var count int64
	require.NoError(t, db.Model(&model.FundEntry{}).Count(&count).Error)
	assert.Zero(t, count)
}
