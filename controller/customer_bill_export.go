package controller

import (
	"context"
	"encoding/csv"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/billpdf"
	"github.com/gin-gonic/gin"
	"github.com/shopspring/decimal"
)

func ExportCustomerBill(c *gin.Context) {
	ctx := c.Request.Context()
	if ctx.Err() != nil {
		return
	}
	detail := c.Query("detail") == "1"
	asPDF := !detail && c.Query("format") != "csv"
	readBill := model.GetCustomerBill
	if asPDF {
		readBill = model.GetCustomerBillWithCurrentCredit
	}
	view, ok := customerBillForRequest(c, readBill)
	if !ok {
		return
	}
	release, acquired, err := service.AcquireCustomerBillExportLock(c.GetInt("id"))
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	if !acquired {
		common.ApiErrorT(c, "Another bill export is running. Try again after it finishes.")
		return
	}
	defer release()
	zh := strings.HasPrefix(c.Query("language"), "zh")
	if asPDF {
		data, err := billpdf.Render(view, zh)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			writeCustomerBillError(c, err)
			return
		}
		c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": view.Number + ".pdf"}))
		c.Header("Cache-Control", "private, no-store")
		c.Data(http.StatusOK, "application/pdf", data)
		return
	}
	file, err := os.CreateTemp("", "newapi-customer-bill-*.csv")
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := file.WriteString("\uFEFF"); err != nil {
		writeCustomerBillError(c, err)
		return
	}
	w := csv.NewWriter(file)
	filename := view.Number + ".csv"
	if detail {
		filename = view.Number + "-usage.csv"
		err = writeCustomerBillDetails(ctx, w, view.CustomerBill, zh)
	} else {
		err = writeCustomerBillSummary(w, view.CustomerBill, zh)
	}
	w.Flush()
	if err == nil {
		err = w.Error()
	}
	if err == nil {
		_, err = file.Seek(0, 0)
	}
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		writeCustomerBillError(c, err)
		return
	}
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", `attachment; filename="`+filename+`"`)
	http.ServeContent(c.Writer, c.Request, filename, time.Time{}, file)
}

func customerBillCSVText(value string) string {
	if trimmed := strings.TrimLeftFunc(value, unicode.IsSpace); trimmed != "" && strings.ContainsRune("=+-@", rune(trimmed[0])) {
		return "'" + value
	}
	return value
}

func writeCustomerBillDetails(ctx context.Context, w *csv.Writer, bill model.CustomerBill, zh bool) error {
	header := []string{"Time (UTC+8)", "Type", "Model", "Key ID", "Key name", "Group", "Reference", "Requests", "Input tokens", "Output tokens", "Cache read", "Cache write", "Images", "Seconds", "Consumption (CNY)", "Credit (CNY)"}
	if zh {
		header = []string{"时间（北京时间）", "类型", "模型", "令牌 ID", "令牌名称", "分组", "请求或任务编号", "调用次数", "输入 Token", "输出 Token", "缓存读取", "缓存写入", "图像张数", "时长（秒）", "消费（元）", "授信（元）"}
	}
	if err := w.Write(header); err != nil {
		return err
	}
	rate, err := decimal.NewFromString(bill.CNYPerQuota)
	if err != nil {
		return err
	}
	location := time.FixedZone("Asia/Shanghai", 8*3600)
	return model.StreamCustomerBillEvents(ctx, bill, func(event model.CustomerBillEvent) error {
		kind := event.Kind
		if zh {
			kind = "消费"
			if event.Kind == "refund" {
				kind = "退款"
			} else if event.Kind == "usage_adjustment" {
				kind = "用量调整"
			} else if event.Requests == 0 {
				kind = "补扣"
			}
		}
		row := []string{time.Unix(event.OccurredAt, 0).In(location).Format(time.DateTime), kind, customerBillCSVText(event.ModelName),
			strconv.Itoa(event.TokenID), customerBillCSVText(event.TokenName), customerBillCSVText(event.GroupName), customerBillCSVText(event.Reference)}
		for _, count := range []int64{event.Requests, event.InputTokens, event.OutputTokens, event.CacheRead, event.CacheWrite, event.Images, event.Seconds} {
			row = append(row, strconv.FormatInt(count, 10))
		}
		return w.Write(append(row, rate.Mul(decimal.NewFromInt(event.Quota)).StringFixed(8), rate.Mul(decimal.NewFromInt(event.CreditQuota)).StringFixed(8)))
	})
}

func writeCustomerBillSummary(w *csv.Writer, bill model.CustomerBill, zh bool) error {
	rate, err := decimal.NewFromString(bill.CNYPerQuota)
	if err != nil {
		return err
	}
	formatMoney := func(quota int64) string { return rate.Mul(decimal.NewFromInt(quota)).StringFixed(2) }
	originalDue, err := bill.OriginalDueCNY()
	if err != nil {
		return err
	}
	repaidBefore := bill.RepaidAtIssueCNY
	if repaidBefore == "" {
		repaidBefore = formatMoney(bill.RepaidAtIssueQuota)
	}
	location := time.FixedZone("Asia/Shanghai", 8*3600)
	date := func(unix int64) string { return time.Unix(unix, 0).In(location).Format(time.DateOnly) }
	type summaryRow struct{ english, chinese, value string }
	rows := []summaryRow{
		{"Bill number", "账单号", bill.Number},
		{"Customer", "客户", customerBillCSVText(bill.Username)},
		{"Start date", "开始日期", date(bill.Start)},
		{"End date", "结束日期", date(bill.End - 1)},
		{"Issue date", "出账日期", date(bill.IssuedAt)},
		{"Due date", "付款到期日", date(bill.Due - 1)},
		{"Currency", "币种", "CNY"},
		{"Consumption", "本期消费", rate.Mul(bill.BilledConsumptionQuota()).StringFixed(2)},
	}
	if bill.CarriedDebtQuota > 0 {
		rows = append(rows, summaryRow{"Of which, prior unbilled debt", "其中以前未出账欠款", formatMoney(bill.CarriedDebtQuota)})
	}
	rows = append(rows, []summaryRow{
		{"Wallet used", "余额扣款", formatMoney(bill.Totals.WalletQuota)},
		{"Credit used", "授信扣款", formatMoney(bill.Totals.CreditQuota)},
		{"Repaid before issue", "出账前已还", repaidBefore},
		{"Due at issue", "出账时应还", originalDue},
		{"Historical debt at issue", "出账时历史欠款", formatMoney(bill.HistoricalAtIssueQuota)},
		{"Earlier bills outstanding at issue", "出账时以前账期未结", formatMoney(bill.EarlierAtIssueQuota)},
		{"Credit limit at issue", "出账时授信上限", formatMoney(int64(bill.CreditLimitAtIssue))},
		{"Available credit at issue", "出账时可用授信", formatMoney(int64(bill.CreditAvailableAtIssue))},
	}...)
	for _, row := range rows {
		label := row.english
		if zh {
			label = row.chinese
		}
		if err := w.Write([]string{label, row.value}); err != nil {
			return err
		}
	}
	header := []string{"Model", "Requests", "Input tokens", "Output tokens", "Cache read", "Cache write", "Images", "Seconds", "Consumption (CNY)", "Wallet (CNY)", "Credit (CNY)"}
	if zh {
		header = []string{"模型", "调用次数", "输入 Token", "输出 Token", "缓存读取", "缓存写入", "图像张数", "时长（秒）", "消费（元）", "余额（元）", "授信（元）"}
	}
	if err := w.Write(header); err != nil {
		return err
	}
	for _, line := range bill.Lines {
		row := []string{customerBillCSVText(line.ModelName)}
		for _, count := range []int64{line.Requests, line.InputTokens, line.OutputTokens, line.CacheRead, line.CacheWrite, line.Images, line.Seconds} {
			row = append(row, strconv.FormatInt(count, 10))
		}
		if err := w.Write(append(row, rate.Mul(decimal.NewFromInt(line.Quota)).StringFixed(6), rate.Mul(decimal.NewFromInt(line.WalletQuota)).StringFixed(6), rate.Mul(decimal.NewFromInt(line.CreditQuota)).StringFixed(6))); err != nil {
			return err
		}
	}
	return nil
}
