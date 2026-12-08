package billpdf

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/ledongthuc/pdf"
	"github.com/stretchr/testify/require"
)

func TestRenderKeepsModelSummaryOnOnePage(t *testing.T) {
	issuedAt := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	bill := model.CustomerBillView{
		CustomerBill: model.CustomerBill{
			Number:           "wanling-202612-f0d28ba6da1f",
			Start:            issuedAt.AddDate(0, -1, 0).Unix(),
			End:              issuedAt.Unix(),
			Due:              issuedAt.AddDate(0, 0, 30).Unix(),
			IssuedAt:         issuedAt.Unix(),
			CNYPerQuota:      "1",
			OriginalDueQuota: 153,
		},
		OutstandingQuota: 123,
		OutstandingCNY:   "123.00",
		RepaidQuota:      30,
		PaymentsPending:  true,
	}
	for i := int64(1); i <= 17; i++ {
		bill.Lines = append(bill.Lines, model.CustomerBillLine{
			ModelName: fmt.Sprintf("Model %02d", i), InputTokens: 1000 * i, OutputTokens: 100 * i, Quota: i,
		})
		bill.Totals.Quota += i
	}

	content := readBillPDF(t, bill)
	require.Contains(t, content, "Model 17")
	require.NotContains(t, content, "Model 06")
	require.Contains(t, content, "其余 6 个模型")
	require.Contains(t, content, "21,000")
	require.Contains(t, content, "2,100")
	require.Contains(t, content, "¥21.00")
	require.Contains(t, content, "¥153.00")
	require.Contains(t, content, "待核对")
	require.NotContains(t, content, "¥123.00")
}

func TestRenderPreservesFractionalModelCharges(t *testing.T) {
	bill := model.CustomerBillView{
		OutstandingCNY: "0.00",
		CustomerBill: model.CustomerBill{
			CNYPerQuota: "0.001",
			Lines: []model.CustomerBillLine{
				{ModelName: "Model A", Quota: 4},
				{ModelName: "Model B", Quota: 4},
			},
			Totals: model.CustomerBillLine{Quota: 8},
		},
	}
	content := readBillPDF(t, bill)
	require.Equal(t, 2, strings.Count(content, "¥0.004"))
	require.Contains(t, content, "¥0.008")
	require.NotContains(t, content, "舍入差额")

	bill.CNYPerQuota = "0.00000035"
	content = readBillPDF(t, bill)
	require.Contains(t, content, "舍入差额")
	require.Contains(t, content, "¥0.000003")
	// Two displayed rows of ¥0.000001 need a +¥0.000001 adjustment.
	require.Equal(t, 3, strings.Count(content, "¥0.000001"))
}

func TestRenderShowsOnlyTheRemainingAmountAndDueDateInPaymentBox(t *testing.T) {
	bill := model.CustomerBillView{
		CustomerBill: model.CustomerBill{
			CNYPerQuota: "1", OriginalDueQuota: 55, RepaidAtIssueQuota: 15,
			Due: time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC).Unix(),
		},
		RepaidQuota: 40, OutstandingQuota: 30, OutstandingCNY: "30.00",
	}
	content := readBillPDF(t, bill)
	require.Contains(t, content, "剩余待付")
	require.Contains(t, content, "¥30.00")
	require.Contains(t, content, "2026-12-31")
	require.NotContains(t, content, "出账时应还")
	require.NotContains(t, content, "抵扣")

	// With a fractional quota conversion, the API's collectible amount is
	// authoritative. Recomputing the balance from quotas would show ¥50.40.
	bill.CNYPerQuota = "0.8"
	bill.OutstandingQuota, bill.OutstandingCNY = 63, "50.00"
	content = readBillPDF(t, bill)
	require.Contains(t, content, "¥50.00")
	require.NotContains(t, content, "¥50.40")

	bill.OutstandingCNY = ""
	_, err := Render(bill, true)
	require.Error(t, err)
}

func readBillPDF(t *testing.T, bill model.CustomerBillView) string {
	t.Helper()
	data, err := Render(bill, true)
	require.NoError(t, err)
	reader, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	require.NoError(t, err)
	require.Equal(t, 1, reader.NumPage())
	content, err := reader.Page(1).GetPlainText(nil)
	require.NoError(t, err)
	return content
}
