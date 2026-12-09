package controller

import (
	"errors"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

func customerBillUserID(c *gin.Context, allowDeleted bool) (int, bool) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return 0, false
	}
	var user model.User
	query := model.DB.Select("id", "role")
	if allowDeleted {
		query = query.Unscoped()
	}
	err = query.First(&user, id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) && allowDeleted && c.GetInt("role") == common.RoleRootUser {
		return id, true
	}
	if err != nil {
		writeCustomerBillError(c, err)
		return 0, false
	}
	if !canManageTargetRole(c.GetInt("role"), user.Role) {
		common.ApiErrorT(c, "No permission to access users of same or higher level")
		return 0, false
	}
	return id, true
}

func writeCustomerBillError(c *gin.Context, err error) {
	switch {
	case errors.Is(err, model.ErrCustomerBillCurrency):
		common.ApiErrorT(c, "Configure a positive CNY conversion rate")
	case errors.Is(err, model.ErrCustomerBillBalance):
		common.ApiErrorT(c, "Customer billing credit does not match the account balance")
	case errors.Is(err, gorm.ErrRecordNotFound):
		common.ApiErrorT(c, "Record not found")
	default:
		common.SysError(common.LogText("customer billing request failed: %s", err.Error()))
		common.ApiErrorT(c, "Customer billing request failed")
	}
}

func GetCustomerBillingStatus(c *gin.Context) {
	id, ok := customerBillUserID(c, false)
	if !ok {
		return
	}
	status, err := model.GetCustomerBillingStatus(id)
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	common.ApiSuccess(c, status)
}

func ListCustomerBills(c *gin.Context) {
	id, ok := customerBillUserID(c, true)
	if !ok {
		return
	}
	page := common.GetPageQuery(c)
	if page.PageSize < 1 || page.Page < 1 || page.Page > 1_000_000 {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	bills, err := model.ListCustomerBills(id, page.GetPageSize(), page.GetStartIdx())
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	page.SetItems(bills.Items)
	page.SetTotal(int(bills.Total))
	common.ApiSuccess(c, struct {
		*common.PageInfo
		Status *model.CustomerBillingStatus `json:"status,omitempty"`
	}{PageInfo: page, Status: bills.Status})
}

func customerBillForRequest(c *gin.Context, readBill func(userID, billID int) (model.CustomerBillView, error)) (model.CustomerBillView, bool) {
	id, ok := customerBillUserID(c, true)
	if !ok {
		return model.CustomerBillView{}, false
	}
	billID, err := strconv.Atoi(c.Param("bill_id"))
	if err != nil || billID <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return model.CustomerBillView{}, false
	}
	view, err := readBill(id, billID)
	if err != nil {
		writeCustomerBillError(c, err)
		return model.CustomerBillView{}, false
	}
	return view, true
}

func GetCustomerBill(c *gin.Context) {
	if view, ok := customerBillForRequest(c, model.GetCustomerBill); ok {
		common.ApiSuccess(c, view)
	}
}
