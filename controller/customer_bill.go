package controller

import (
	"errors"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

type customerBillRequest struct {
	StartDate string `json:"start_date"`
	EndDate   string `json:"end_date"`
	DueDate   string `json:"due_date"`
	Revision  string `json:"revision"`
}

func parseCustomerBillPeriod(request customerBillRequest) (model.CustomerBillPeriod, error) {
	start, startErr := model.CustomerBillDate(request.StartDate)
	end, endErr := model.CustomerBillDate(request.EndDate)
	due, dueErr := model.CustomerBillDate(request.DueDate)
	if startErr != nil || endErr != nil || dueErr != nil || end.Before(start) || due.Before(end) {
		return model.CustomerBillPeriod{}, model.ErrCustomerBillPeriod
	}
	return model.CustomerBillPeriod{Start: start.Unix(), End: end.AddDate(0, 0, 1).Unix(), Due: due.AddDate(0, 0, 1).Unix()}, nil
}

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
	case errors.Is(err, model.ErrCustomerBillPeriod):
		common.ApiErrorT(c, "Select valid billing dates. Issue only for completed dates after billing was enabled and choose a future due date.")
	case errors.Is(err, model.ErrCustomerBillInactive):
		common.ApiErrorT(c, "Set a positive credit limit to start customer billing.")
	case errors.Is(err, model.ErrCustomerBillOverlap):
		common.ApiErrorT(c, "The selected dates overlap an issued bill")
	case errors.Is(err, model.ErrCustomerBillEmpty):
		common.ApiErrorT(c, "No settled usage was found for the selected dates")
	case errors.Is(err, model.ErrCustomerBillCurrency):
		common.ApiErrorT(c, "Configure a positive CNY conversion rate")
	case errors.Is(err, model.ErrCustomerBillBalance):
		common.ApiErrorT(c, "Customer billing credit does not match the account balance")
	case errors.Is(err, model.ErrCustomerBillChanged):
		common.ApiErrorT(c, "The bill changed. Preview it again before issuing.")
	case errors.Is(err, model.ErrUserQuotaPermission):
		common.ApiErrorT(c, "No permission to access users of same or higher level")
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

func PreviewCustomerBill(c *gin.Context) {
	buildCustomerBill(c, false)
}

func IssueCustomerBill(c *gin.Context) {
	buildCustomerBill(c, true)
}

func buildCustomerBill(c *gin.Context, issue bool) {
	id, ok := customerBillUserID(c, false)
	if !ok {
		return
	}
	var request customerBillRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		common.ApiErrorT(c, "Invalid parameters")
		return
	}
	period, err := parseCustomerBillPeriod(request)
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	var view model.CustomerBillView
	if issue {
		if len(request.Revision) != 64 {
			writeCustomerBillError(c, model.ErrCustomerBillChanged)
			return
		}
		view, err = model.IssueCustomerBill(id, c.GetInt("role"), c.GetInt("id"), period, request.Revision)
	} else {
		view, err = model.PreviewCustomerBill(id, period)
	}
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	common.ApiSuccess(c, view)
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
	items, count, err := model.ListCustomerBills(id, page.GetPageSize(), page.GetStartIdx())
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	page.SetItems(items)
	page.SetTotal(int(count))
	common.ApiSuccess(c, page)
}

func customerBillForRequest(c *gin.Context) (model.CustomerBillView, bool) {
	id, ok := customerBillUserID(c, true)
	if !ok {
		return model.CustomerBillView{}, false
	}
	billID, err := strconv.Atoi(c.Param("bill_id"))
	if err != nil || billID <= 0 {
		common.ApiErrorT(c, "Invalid parameters")
		return model.CustomerBillView{}, false
	}
	view, err := model.GetCustomerBill(id, billID)
	if err != nil {
		writeCustomerBillError(c, err)
		return model.CustomerBillView{}, false
	}
	return view, true
}

func GetCustomerBill(c *gin.Context) {
	if view, ok := customerBillForRequest(c); ok {
		common.ApiSuccess(c, view)
	}
}
