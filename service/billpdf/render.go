package billpdf

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"embed"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/QuantumNous/new-api/model"
	"github.com/go-pdf/fpdf"
	"github.com/shopspring/decimal"
	"golang.org/x/image/font/sfnt"
)

const (
	margin         = 38.0
	maxModelRows   = 12
	usagePrecision = 6
)

// Static regular face of Noto Sans SC, BMP subset for selectable PDF text.
// Source: https://github.com/notofonts/noto-cjk/tree/523d033d6cb47f4a80c58a35753646f5c3608a78/Sans/Variable/TTF/Subset
//
//go:embed fonts/*
var fontFiles embed.FS

type billFont struct {
	data []byte
	face *sfnt.Font
}

var loadFont = sync.OnceValues(func() (billFont, error) {
	file, err := fontFiles.Open("fonts/WanlingBillSans-Regular.ttf.gz")
	if err != nil {
		return billFont{}, err
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return billFont{}, err
	}
	defer reader.Close()
	data, err := io.ReadAll(reader)
	if err != nil {
		return billFont{}, err
	}
	face, err := sfnt.Parse(data)
	return billFont{data: data, face: face}, err
})

type document struct {
	pdf   *fpdf.Fpdf
	font  *sfnt.Font
	width float64
	rate  decimal.Decimal
	zh    bool
}

// Render makes a single customer-facing statement with issued usage, current
// account credit, payments applied, and the reconciled amount due.
func Render(bill model.CustomerBillView, zh bool) ([]byte, error) {
	rate, err := decimal.NewFromString(bill.CNYPerQuota)
	if err != nil {
		return nil, err
	}
	payable, err := decimal.NewFromString(bill.OutstandingCNY)
	if err != nil {
		return nil, err
	}
	repaid := decimal.Zero
	if bill.RepaidCNY != "" {
		repaid, err = decimal.NewFromString(bill.RepaidCNY)
		if err != nil {
			return nil, err
		}
	}
	font, err := loadFont()
	if err != nil {
		return nil, err
	}
	pdf := fpdf.New("P", "pt", "A4", "")
	pdf.SetTitle(bill.Number, true)
	pdf.SetAuthor("万灵AI", true)
	pdf.SetAutoPageBreak(false, 0)
	pdf.SetCellMargin(0)
	pdf.AddUTF8FontFromBytes("invoice", "", font.data)
	pdf.AddPage()
	pageWidth, _ := pdf.GetPageSize()
	doc := document{pdf: pdf, font: font.face, width: pageWidth - 2*margin, rate: rate, zh: zh}
	pdf.SetLang(doc.label("zh-CN", "en"))
	doc.header(bill.CustomerBill)
	doc.summary(bill.CustomerBill, bill.CurrentCredit)
	applied := formatMoney(repaid)
	if bill.PaymentsPending {
		applied = doc.label("待核对", "Pending review")
	}
	y := doc.usage(bill.CustomerBill, applied)
	doc.payment(bill, y, formatMoney(payable))
	var result bytes.Buffer
	if err := pdf.Output(&result); err != nil {
		return nil, err
	}
	return result.Bytes(), nil
}

func (d document) header(bill model.CustomerBill) {
	const rightWidth = 193.0
	d.emphasis(margin, 43, d.width-rightWidth-10, 32, 20, "L", d.label("万灵AI · 模型服务账单", "Wanling AI · Model services"))
	d.emphasis(margin+d.width-rightWidth, 46, rightWidth, 22, 11, "R", bill.Number)
	d.pdf.SetTextColor(91, 96, 106)
	d.cell(margin, 78, d.width-rightWidth, 17, 10, "L", d.label("账期 ", "Billing period ")+date(bill.Start)+" - "+date(bill.End-1))
	d.cell(margin+d.width-rightWidth, 78, rightWidth, 17, 10, "R", d.label("出账日 ", "Issued ")+date(bill.IssuedAt))
	d.rule(106)
}

func (d document) summary(bill model.CustomerBill, credit *model.CustomerBillCredit) {
	const gap, top, height, padding = 8.0, 121.0, 61.0, 10.0
	consumption := d.rate.Mul(bill.BilledConsumptionQuota()).Round(usagePrecision)
	walletUsed := formatMoney(d.cny(bill.Totals.WalletQuota).Round(usagePrecision))
	available := "-"
	if credit != nil {
		money := func(quota int) string {
			return formatMoney(credit.CNYPerQuota.Mul(decimal.NewFromInt(int64(quota))).Round(2))
		}
		available = money(credit.Available) + "/" + strings.TrimPrefix(money(credit.Limit), "¥")
	}
	cards := []struct{ label, value string }{
		{d.label("本期消费", "Period consumption"), formatMoney(consumption)},
		{d.label("预充值消费", "Prepaid usage"), walletUsed},
		{d.label("授信剩余额度", "Credit remaining / total"), available},
	}
	cardWidth := (d.width - float64(len(cards)-1)*gap) / float64(len(cards))
	d.pdf.SetFillColor(246, 247, 249)
	for i, card := range cards {
		x := margin + float64(i)*(cardWidth+gap)
		d.pdf.RoundedRect(x, top, cardWidth, height, 6, "1234", "F")
		d.pdf.SetTextColor(91, 96, 106)
		d.cell(x+padding, top+9, cardWidth-2*padding, 15, 9, "L", card.label)
		d.emphasis(x+padding, top+27, cardWidth-2*padding, 24, 17, "L", card.value)
	}
}

func (d document) usage(bill model.CustomerBill, applied string) float64 {
	const tokenWidth, amountWidth, rowHeight = 91.0, 106.0, 24.0
	y := 195.0
	modelWidth := d.width - 2*tokenWidth - amountWidth
	row := func(values [4]string, size float64) {
		x := margin
		for i, width := range []float64{modelWidth, tokenWidth, tokenWidth, amountWidth} {
			align := "R"
			if i == 0 {
				align = "L"
			}
			d.cell(x+3, y, width-6, rowHeight, size, align, values[i])
			x += width
		}
		y += rowHeight
		d.rule(y)
	}
	d.pdf.SetTextColor(91, 96, 106)
	row([4]string{d.label("模型", "Model"), d.label("输入 Token", "Input tokens"), d.label("输出 Token", "Output tokens"), d.label("金额（CNY）", "Amount (CNY)")}, 9)
	d.pdf.SetTextColor(33, 38, 48)
	lines := slices.Clone(bill.Lines)
	slices.SortStableFunc(lines, func(a, b model.CustomerBillLine) int {
		return cmp.Compare(b.Quota, a.Quota)
	})
	if len(lines) > maxModelRows {
		rest := lines[maxModelRows-1:]
		group := model.CustomerBillLine{
			ModelName: fmt.Sprintf(d.label("其余 %d 个模型", "%d other models"), len(rest)),
		}
		for _, line := range rest {
			group.InputTokens += line.InputTokens
			group.OutputTokens += line.OutputTokens
			group.Quota += line.Quota
		}
		lines = append(lines[:maxModelRows-1], group)
	}
	var displayedSum decimal.Decimal
	for _, line := range lines {
		amount := d.cny(line.Quota).Round(usagePrecision)
		displayedSum = displayedSum.Add(amount)
		row([4]string{line.ModelName, grouped(fmt.Sprint(line.InputTokens)), grouped(fmt.Sprint(line.OutputTokens)), formatMoney(amount)}, 10)
	}
	total := d.cny(bill.Totals.Quota).Round(usagePrecision)
	if difference := total.Sub(displayedSum); !difference.IsZero() {
		row([4]string{d.label("舍入差额", "Rounding difference"), "", "", formatMoney(difference)}, 9)
	}
	d.emphasis(margin+3, y, modelWidth-6, 28, 10, "L", d.label("模型费用合计", "Total model charges"))
	d.emphasis(margin+d.width-amountWidth, y, amountWidth-3, 28, 11, "R", formatMoney(total))
	y += 28
	d.pdf.SetTextColor(91, 96, 106)
	d.cell(margin+3, y, modelWidth-6, 21, 10, "L", d.label("本期已回款", "Payments applied"))
	d.cell(margin+d.width-amountWidth, y, amountWidth-3, 21, 10, "R", applied)
	return y + 35
}

func (d document) payment(bill model.CustomerBillView, y float64, amount string) {
	const padding, height = 13.0, 68.0
	inner := d.width - padding*2
	d.pdf.SetFillColor(252, 240, 236)
	d.pdf.RoundedRect(margin, y, d.width, height, 6, "1234", "F")
	x := margin + padding
	d.pdf.SetTextColor(110, 55, 47)
	d.cell(x, y+9, inner/2, 16, 10, "L", d.label("剩余待付", "Remaining due"))
	d.cell(x+inner/2, y+9, inner/2, 16, 10, "R", d.label("到期还款日", "Payment due"))
	if bill.PaymentsPending {
		amount = d.label("待核对", "Pending review")
	}
	d.emphasis(x, y+27, inner/2, 30, 23, "L", amount)
	d.emphasis(x+inner/2, y+27, inner/2, 30, 15, "R", date(bill.Due-1))
	y += height + 15
	d.pdf.SetTextColor(33, 38, 48)
	d.cell(margin, y, d.width, 18, 10, "L", d.label("客户 ", "Customer ")+bill.Username)
	d.pdf.SetTextColor(91, 96, 106)
	y += 22
	var note string
	if bill.PaymentsPending {
		note = d.label("已收到的部分款项待核对，请先确认待付金额。", "Some payments are awaiting reconciliation. Confirm the amount due before paying.")
	} else if bill.OutstandingQuota == 0 {
		note = d.label("本账单已结清。", "This bill is settled.")
	}
	if note != "" {
		d.cell(margin, y, d.width, 15, 9, "L", note)
		y += 18
	}
	if bill.AdjustmentQuota != 0 || bill.AdjustmentCreditQuota != 0 {
		d.cell(margin, y, d.width, 15, 9, "L", d.label("出账后消费调整 ", "Post-issue usage adjustment ")+d.money(bill.AdjustmentQuota)+
			"   ·   "+d.label("授信调整 ", "Credit adjustment ")+d.money(bill.AdjustmentCreditQuota))
	}
}

func (d document) label(zh, en string) string {
	if d.zh {
		return zh
	}
	return en
}

func (d document) rule(y float64) {
	d.pdf.SetDrawColor(228, 231, 235)
	d.pdf.SetLineWidth(0.55)
	d.pdf.Line(margin, y, margin+d.width, y)
}

func (d document) emphasis(x, y, w, h, size float64, align, text string) {
	d.pdf.SetTextColor(26, 31, 40)
	d.pdf.SetDrawColor(26, 31, 40)
	d.pdf.SetLineWidth(0.24)
	d.pdf.SetTextRenderingMode(2)
	d.cell(x, y, w, h, size, align, text)
	d.pdf.SetTextRenderingMode(0)
}

func (d document) cell(x, y, w, h, size float64, align, text string) {
	var glyphBuffer sfnt.Buffer
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		glyph, _ := d.font.GlyphIndex(&glyphBuffer, r)
		if glyph == 0 {
			return '?'
		}
		return r
	}, text)
	d.pdf.SetFont("invoice", "", size)
	if width := d.pdf.GetStringWidth(text); width > w {
		d.pdf.SetFontSize(size * w / width)
	}
	d.pdf.SetXY(x, y)
	d.pdf.CellFormat(w, h, text, "", 0, align, false, 0, "")
}

var beijing = time.FixedZone("Asia/Shanghai", 8*3600)

func date(unix int64) string {
	return time.Unix(unix, 0).In(beijing).Format(time.DateOnly)
}

func (d document) money(quota int64) string {
	return formatMoney(d.cny(quota).Round(2))
}

func (d document) cny(quota int64) decimal.Decimal {
	return d.rate.Mul(decimal.NewFromInt(quota))
}

func formatMoney(value decimal.Decimal) string {
	whole, fraction, _ := strings.Cut(value.Abs().String(), ".")
	if len(fraction) < 2 {
		fraction = (fraction + "00")[:2]
	}
	sign := ""
	if value.IsNegative() {
		sign = "-"
	}
	return sign + "¥" + grouped(whole) + "." + fraction
}

func grouped(digits string) string {
	digits, negative := strings.CutPrefix(digits, "-")
	var value strings.Builder
	if negative {
		value.WriteByte('-')
	}
	for i, digit := range digits {
		if i > 0 && (len(digits)-i)%3 == 0 {
			value.WriteByte(',')
		}
		value.WriteRune(digit)
	}
	return value.String()
}
