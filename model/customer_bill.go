package model

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	ErrCustomerBillInactive = errors.New("customer billing is not enabled")
	ErrCustomerBillPeriod   = errors.New("invalid customer bill period")
	ErrCustomerBillOverlap  = errors.New("customer bill period overlaps an issued bill")
	ErrCustomerBillBalance  = errors.New("customer bill credit does not match the account balance")
	ErrCustomerBillCurrency = errors.New("a positive CNY conversion rate is required")
)

const (
	customerBillOpening     = "opening"
	customerBillCharge      = "charge"
	customerBillRefund      = "refund"
	customerBillUsageChange = "usage_adjustment"
)

var customerBillTimezone = time.FixedZone("Asia/Shanghai", 8*3600)

type CustomerBillPeriod struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"` // Exclusive.
	Due   int64 `json:"due"` // Exclusive end of the due date.
}

type CustomerBillUsage struct {
	Reference       string `json:"reference" gorm:"size:191"`
	ModelName       string `json:"model_name" gorm:"size:255"`
	TokenName       string `json:"token_name" gorm:"size:255"`
	GroupName       string `json:"group_name" gorm:"size:64"`
	TokenID         int    `json:"token_id"`
	ChannelID       int    `json:"channel_id"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheRead       int64  `json:"cache_read"`
	CacheWrite      int64  `json:"cache_write"`
	Images          int64  `json:"images"`
	Seconds         int64  `json:"seconds"`
	OccurredAt      int64  `json:"occurred_at" gorm:"index:idx_cbe_fifo,priority:2"`
	ParentReference string `json:"-" gorm:"-"`
	Adjustment      bool   `json:"-" gorm:"-"`
}

// Financial facts are append-only. BillID assigns a fact to a document and
// RemainingQuota is the unpaid portion of a charge or the opening balance.
type CustomerBillEvent struct {
	Id                 int    `json:"id" gorm:"index:idx_cbe_fifo,priority:3"`
	UserID             int    `json:"user_id" gorm:"uniqueIndex:idx_cbe_user_key,priority:1;index:idx_cbe_user_time,priority:1;index:idx_cbe_fifo,priority:1"`
	EventKey           string `json:"-" gorm:"size:64;not null;uniqueIndex:idx_cbe_user_key,priority:2"`
	Kind               string `json:"kind" gorm:"size:16;not null"`
	BillID             int    `json:"bill_id" gorm:"index"`
	ParentID           int    `json:"parent_id" gorm:"index"`
	PeriodAt           int64  `json:"-" gorm:"index:idx_cbe_user_time,priority:2"`
	LegacyOrigin       bool   `json:"-"`
	Quota              int64  `json:"quota,string"`
	CreditQuota        int64  `json:"credit_quota,string"`
	RemainingQuota     int64  `json:"remaining_quota,string"`
	WalletDebtQuota    int64  `json:"wallet_debt_quota,string" gorm:"not null;default:0"`
	Requests           int64  `json:"requests"`
	OpeningFundEntryID *int   `json:"-"`
	CustomerBillUsage  `gorm:"embedded"`
}

type CustomerBillAllocation struct {
	Id          int    `json:"id"`
	EventID     int    `json:"event_id" gorm:"uniqueIndex:idx_cba_event_receipt,priority:1"`
	FundEntryID int    `json:"fund_entry_id" gorm:"uniqueIndex:idx_cba_event_receipt,priority:2;index"`
	Quota       int64  `json:"quota,string"`
	AppliedFen  *int64 `json:"-"`
}

type CustomerBillLine struct {
	ModelName       string `json:"model_name"`
	Requests        int64  `json:"requests"`
	InputTokens     int64  `json:"input_tokens"`
	OutputTokens    int64  `json:"output_tokens"`
	CacheRead       int64  `json:"cache_read"`
	CacheWrite      int64  `json:"cache_write"`
	Images          int64  `json:"images"`
	Seconds         int64  `json:"seconds"`
	Quota           int64  `json:"quota,string"`
	CreditQuota     int64  `json:"credit_quota,string"`
	WalletQuota     int64  `json:"wallet_quota,string"`
	WalletDebtQuota int64  `json:"wallet_debt_quota,string,omitempty"`
}

type CustomerBill struct {
	Id                     int                `json:"id"`
	UserID                 int                `json:"user_id" gorm:"index:idx_cb_user_period,priority:1"`
	Username               string             `json:"username" gorm:"size:100"`
	Number                 string             `json:"number" gorm:"size:64;uniqueIndex;not null"`
	Start                  int64              `json:"start" gorm:"index:idx_cb_user_period,priority:2"`
	End                    int64              `json:"end"`
	Due                    int64              `json:"due"`
	IssuedAt               int64              `json:"issued_at"`
	IssuedBy               int                `json:"issued_by"`
	MonthlyPeriod          int64              `json:"-" gorm:"not null;default:0"`
	CarriedDebtQuota       int64              `json:"carried_debt_quota,string" gorm:"not null;default:0"`
	CarryFundEntryCutoff   int                `json:"-" gorm:"not null;default:0"`
	CNYPerQuota            string             `json:"cny_per_quota" gorm:"size:64"`
	LastEventID            int                `json:"-"`
	OriginalDueFen         *int64             `json:"-"`
	OriginalDueQuota       int64              `json:"original_due_quota,string"`
	OriginalWalletDueQuota int64              `json:"original_wallet_due_quota,string" gorm:"not null;default:0"`
	RepaidAtIssueQuota     int64              `json:"repaid_at_issue_quota,string"`
	RepaidAtIssueCNY       string             `json:"repaid_at_issue_cny,omitempty" gorm:"size:96"`
	HistoricalAtIssueQuota int64              `json:"historical_at_issue_quota,string"`
	EarlierAtIssueQuota    int64              `json:"earlier_at_issue_quota,string"`
	CreditLimitAtIssue     int                `json:"credit_limit_at_issue"`
	CreditAvailableAtIssue int                `json:"credit_available_at_issue"`
	Totals                 CustomerBillLine   `json:"totals" gorm:"serializer:json;type:text"`
	Lines                  []CustomerBillLine `json:"lines" gorm:"serializer:json;type:text"`
}

// BilledConsumptionQuota preserves the amount shown on historical statements
// that included carried debt. New statements contain only the period's usage.
func (bill CustomerBill) BilledConsumptionQuota() decimal.Decimal {
	return decimal.NewFromInt(bill.Totals.Quota).Add(decimal.NewFromInt(bill.CarriedDebtQuota))
}

type CustomerBillPayment struct {
	FundEntryID int    `json:"fund_entry_id"`
	CreatedAt   int64  `json:"created_at"`
	Source      string `json:"source"`
	Quota       int64  `json:"quota,string"`
	AppliedCNY  string `json:"applied_cny"`
	AppliedFen  int64  `json:"-"`
	PricedQuota int64  `json:"-"`
}

type CustomerBillView struct {
	CustomerBill
	OutstandingQuota           int64                 `json:"outstanding_quota,string"`
	OutstandingCNY             string                `json:"outstanding_cny"`
	DueAtIssueCNY              string                `json:"due_at_issue_cny"`
	RepaidCNY                  string                `json:"repaid_cny"`
	RepaidAfterIssueCNY        string                `json:"repaid_after_issue_cny"`
	RepaidQuota                int64                 `json:"repaid_quota,string"`
	HistoricalOutstandingQuota int64                 `json:"historical_outstanding_quota,string"`
	AdjustmentQuota            int64                 `json:"adjustment_quota,string"`
	AdjustmentCreditQuota      int64                 `json:"adjustment_credit_quota,string"`
	Payments                   []CustomerBillPayment `json:"payments"`
	PaymentsPending            bool                  `json:"payments_pending"`
	CurrentCredit              *CustomerBillCredit   `json:"-"`
}

type CustomerBillCredit struct {
	Limit       int
	Available   int
	CNYPerQuota decimal.Decimal
}

type CustomerBillListItem struct {
	CustomerBill
	OutstandingQuota int64  `json:"outstanding_quota,string"`
	OutstandingCNY   string `json:"outstanding_cny"`
	PaymentsPending  bool   `json:"payments_pending"`
}

type CustomerBillingStatus struct {
	StartedAt                  int64  `json:"started_at"`
	HistoricalOutstandingQuota int64  `json:"historical_outstanding_quota,string"`
	PendingRepaymentQuota      int64  `json:"pending_repayment_quota,string"`
	PaymentsPending            bool   `json:"payments_pending"`
	CreditLimit                int    `json:"credit_limit"`
	CreditUsed                 int    `json:"credit_used"`
	CNYPerQuota                string `json:"cny_per_quota"`
}

func customerBillCNYPerQuota() (decimal.Decimal, error) {
	rate, units := operation_setting.USDExchangeRate, common.QuotaPerUnit
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || units <= 0 || math.IsNaN(units) || math.IsInf(units, 0) {
		return decimal.Zero, ErrCustomerBillCurrency
	}
	converted := decimal.NewFromFloat(rate).DivRound(decimal.NewFromFloat(units), 24)
	if !converted.IsPositive() {
		return decimal.Zero, ErrCustomerBillCurrency
	}
	return converted, nil
}

// The caller holds the user row lock. Capture outstanding credit and the
// receipt cutoff before tracking new charges for this account.
func startCustomerBillingOnCredit(tx *gorm.DB, user *User, startedAt int64) error {
	if user.CreditLimit <= 0 || user.CustomerBillingStartedAt > 0 {
		return nil
	}
	var lastEntryID int
	if err := tx.Model(&FundEntry{}).Where("user_id = ?", user.Id).Select("COALESCE(MAX(id), 0)").Scan(&lastEntryID).Error; err != nil {
		return err
	}
	opening := CustomerBillEvent{UserID: user.Id, EventKey: customerBillOpening, Kind: customerBillOpening,
		CreditQuota: int64(user.CreditUsed), RemainingQuota: int64(user.CreditUsed), OpeningFundEntryID: &lastEntryID,
		CustomerBillUsage: CustomerBillUsage{OccurredAt: startedAt}}
	if err := tx.Create(&opening).Error; err != nil {
		return err
	}
	if err := tx.Model(user).UpdateColumn("customer_billing_started_at", startedAt).Error; err != nil {
		return err
	}
	user.CustomerBillingStartedAt = startedAt
	return nil
}

// Credit grants and new charges start billing themselves. Older accounts with
// existing credit can still start billing on the first status request.
func ensureCustomerBillingStarted(userID int) error {
	var user User
	err := DB.Select("credit_limit", "customer_billing_started_at").First(&user, userID).Error
	if err != nil || user.CustomerBillingStartedAt > 0 || user.CreditLimit <= 0 {
		return err
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		query, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var current User
		if err := lockForUpdate(query).Select("id", "credit_limit", "credit_used", "customer_billing_started_at").Take(&current).Error; err != nil {
			return err
		}
		return startCustomerBillingOnCredit(tx, &current, common.GetTimestamp())
	})
}

func findCustomerBillAccount(db *gorm.DB, userID int) (User, error) {
	var user User
	err := db.Select("id", "username", "quota", "credit_limit", "credit_used", "wallet_reserved_quota", "customer_billing_started_at").
		Where("id = ?", userID).Limit(1).Find(&user).Error
	return user, err
}

func GetCustomerBillingStatus(userID int) (CustomerBillingStatus, error) {
	if err := ensureCustomerBillingStarted(userID); err != nil {
		return CustomerBillingStatus{}, err
	}
	var status CustomerBillingStatus
	err := withCustomerBillSnapshot(func(tx *gorm.DB) error {
		user, err := findCustomerBillAccount(tx, userID)
		if err != nil {
			return err
		}
		if user.Id == 0 {
			return gorm.ErrRecordNotFound
		}
		status, err = readCustomerBillingStatus(tx, user)
		return err
	})
	return status, err
}

func readCustomerBillingStatus(db *gorm.DB, user User) (CustomerBillingStatus, error) {
	// The statement retains its own rate. An invalid current conversion does
	// not hide issued bills or their pending cash status.
	rate, _ := customerBillCNYPerQuota()
	pending, review, err := readCustomerBillPaymentStatus(db, user)
	if err != nil {
		return CustomerBillingStatus{}, err
	}
	opening, err := customerBillHistoricalOutstanding(db, user.Id)
	return CustomerBillingStatus{StartedAt: user.CustomerBillingStartedAt, HistoricalOutstandingQuota: opening,
		PendingRepaymentQuota: pending, PaymentsPending: review, CreditLimit: user.CreditLimit, CreditUsed: user.CreditUsed, CNYPerQuota: rate.String()}, err
}

func customerBillHistoricalOutstanding(db *gorm.DB, userID int) (int64, error) {
	var quota int64
	err := db.Model(&CustomerBillEvent{}).Where("user_id = ? AND kind = ? AND bill_id = 0", userID, customerBillOpening).
		Select("COALESCE(SUM(remaining_quota), 0)").Scan(&quota).Error
	return quota, err
}

type CustomerBillPage struct {
	Items  []CustomerBillListItem
	Total  int64
	Status *CustomerBillingStatus
}

func ListCustomerBills(userID, limit, offset int) (CustomerBillPage, error) {
	if err := ensureCustomerBillingStarted(userID); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return CustomerBillPage{}, err
	}
	var page CustomerBillPage
	err := withCustomerBillSnapshot(func(tx *gorm.DB) error {
		var err error
		page, err = readCustomerBillList(tx, userID, limit, offset)
		return err
	})
	return page, err
}

func readCustomerBillList(db *gorm.DB, userID, limit, offset int) (CustomerBillPage, error) {
	var page CustomerBillPage
	user, err := findCustomerBillAccount(db, userID)
	if err != nil {
		return page, err
	}
	if user.Id != 0 {
		status, err := readCustomerBillingStatus(db, user)
		if err != nil {
			return page, err
		}
		page.Status = &status
	}
	query := db.Model(&CustomerBill{}).Where("user_id = ?", userID)
	if err := query.Count(&page.Total).Error; err != nil {
		return CustomerBillPage{}, err
	}
	rows := make([]CustomerBill, 0)
	if err := query.Omit("lines").Order("start DESC, id DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		return CustomerBillPage{}, err
	}
	page.Items = make([]CustomerBillListItem, len(rows))
	if len(rows) == 0 {
		return page, nil
	}
	ids := make([]int, len(rows))
	for i, bill := range rows {
		ids[i] = bill.Id
		page.Items[i].CustomerBill = bill
		page.Items[i].PaymentsPending = page.Status != nil && page.Status.PaymentsPending
	}
	balances, err := customerBillCashBalances(db, ids, 0, nil)
	if err != nil {
		return CustomerBillPage{}, err
	}
	for i := range page.Items {
		item := &page.Items[i]
		item.OutstandingCNY, item.OutstandingQuota, err = balances[item.Id].display(item.CustomerBill)
		if err != nil {
			return CustomerBillPage{}, err
		}
	}

	return page, nil
}

func customerBillEvents(db *gorm.DB, userID int, period CustomerBillPeriod) *gorm.DB {
	return db.Model(&CustomerBillEvent{}).Where("user_id = ? AND bill_id = 0 AND kind <> ? AND period_at >= ? AND period_at < ?",
		userID, customerBillOpening, period.Start, period.End)
}

func validateCustomerBillPeriod(period CustomerBillPeriod, startedAt int64) error {
	if startedAt <= 0 {
		return ErrCustomerBillInactive
	}
	y, m, d := time.Unix(startedAt, 0).In(customerBillTimezone).Date()
	firstDay := time.Date(y, m, d, 0, 0, 0, 0, customerBillTimezone).Unix()
	if period.Start < firstDay || period.End <= period.Start || period.Due < period.End {
		return ErrCustomerBillPeriod
	}
	return nil
}

func withCustomerBillSnapshot(read func(*gorm.DB) error) error {
	if common.MainDatabaseType() == common.DatabaseTypeSQLite {
		return DB.Transaction(read)
	}
	return DB.Transaction(read, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func collectCustomerBill(db *gorm.DB, user User, period CustomerBillPeriod) (CustomerBill, error) {
	if err := validateCustomerBillPeriod(period, user.CustomerBillingStartedAt); err != nil {
		return CustomerBill{}, err
	}
	var overlapping int64
	if err := db.Model(&CustomerBill{}).Where("user_id = ?", user.Id).
		Where(clause.Lt{Column: clause.Column{Name: "start"}, Value: period.End}).
		Where(clause.Gt{Column: clause.Column{Name: "end"}, Value: period.Start}).Count(&overlapping).Error; err != nil {
		return CustomerBill{}, err
	}
	if overlapping > 0 {
		return CustomerBill{}, ErrCustomerBillOverlap
	}
	rate, err := customerBillCNYPerQuota()
	if err != nil {
		return CustomerBill{}, err
	}
	bill := CustomerBill{UserID: user.Id, Username: user.Username, Start: period.Start,
		End: period.End, Due: period.Due, CNYPerQuota: rate.String(), Lines: make([]CustomerBillLine, 0), CreditLimitAtIssue: user.CreditLimit,
		CreditAvailableAtIssue: user.availableCreditQuota()}
	lines := make(map[string]*CustomerBillLine)
	var batch []CustomerBillEvent
	query := customerBillEvents(db, user.Id, period)
	result := query.FindInBatches(&batch, 500, func(_ *gorm.DB, _ int) error {
		for _, event := range batch {
			line := lines[event.ModelName]
			if line == nil {
				line = &CustomerBillLine{ModelName: event.ModelName}
				lines[event.ModelName] = line
			}
			line.add(event)
			bill.Totals.add(event)
			bill.LastEventID = max(bill.LastEventID, event.Id)
		}
		return nil
	})
	if result.Error != nil {
		return CustomerBill{}, result.Error
	}
	for _, line := range lines {
		bill.Lines = append(bill.Lines, *line)
	}
	sort.Slice(bill.Lines, func(i, j int) bool { return bill.Lines[i].ModelName < bill.Lines[j].ModelName })
	var balance customerBillCashBalance
	if err := db.Table("customer_bill_allocations AS a").
		Where("a.event_id IN (?)", customerBillEvents(db, user.Id, period).Select("id")).
		Select(customerBillAppliedSums).Scan(&balance).Error; err != nil {
		return CustomerBill{}, err
	}
	balance.Principal = bill.Totals.CreditQuota + bill.Totals.WalletDebtQuota
	fen := balance.dueFen(rate)
	dueAtIssue := fen.IntPart()
	bill.OriginalDueFen = &dueAtIssue
	bill.OriginalDueQuota = min(max(balance.Principal, 0), fen.Div(rate.Shift(2)).Ceil().IntPart())
	bill.RepaidAtIssueQuota = balance.paidFen(rate).Div(rate.Shift(2)).Floor().IntPart()
	bill.RepaidAtIssueCNY = balance.paidFen(rate).Shift(-2).StringFixed(2)
	bill.HistoricalAtIssueQuota, err = customerBillHistoricalOutstanding(db, user.Id)
	if err != nil {
		return CustomerBill{}, err
	}
	var earlier []CustomerBill
	if err := db.Where("user_id = ?", user.Id).Where(clause.Lte{Column: clause.Column{Name: "end"}, Value: period.Start}).
		Select("id", "cny_per_quota").Find(&earlier).Error; err != nil {
		return CustomerBill{}, err
	}
	if len(earlier) > 0 {
		ids := make([]int, len(earlier))
		for i := range earlier {
			ids[i] = earlier[i].Id
		}
		balances, err := customerBillCashBalances(db, ids, 0, nil)
		if err != nil {
			return CustomerBill{}, err
		}
		for _, previous := range earlier {
			_, outstanding, err := balances[previous.Id].display(previous)
			if err != nil {
				return CustomerBill{}, err
			}
			bill.EarlierAtIssueQuota += outstanding
		}
	}

	return bill, nil
}

func (line *CustomerBillLine) add(event CustomerBillEvent) {
	line.Requests += event.Requests
	line.InputTokens += event.InputTokens
	line.OutputTokens += event.OutputTokens
	line.CacheRead += event.CacheRead
	line.CacheWrite += event.CacheWrite
	line.Images += event.Images
	line.Seconds += event.Seconds
	line.Quota += event.Quota
	line.CreditQuota += event.CreditQuota
	line.WalletDebtQuota += event.WalletDebtQuota
	line.WalletQuota = line.Quota - line.CreditQuota - line.WalletDebtQuota
}

func storeCustomerBill(tx *gorm.DB, bill *CustomerBill, now time.Time) error {
	bill.Number = "wanling-" + now.In(customerBillTimezone).Format("200601") + "-" + common.GetUUID()[:12]
	bill.IssuedAt = now.Unix()
	if err := tx.Create(bill).Error; err != nil {
		return err
	}
	period := CustomerBillPeriod{Start: bill.Start, End: bill.End}
	return customerBillEvents(tx, bill.UserID, period).
		Where("id <= ?", bill.LastEventID).UpdateColumn("bill_id", bill.Id).Error
}

func GetCustomerBill(userID, id int) (CustomerBillView, error) {
	return getCustomerBill(userID, id, false)
}

// GetCustomerBillWithCurrentCredit reads the account credit and bill amounts in
// the same database snapshot, so a concurrent receipt cannot split the view.
func GetCustomerBillWithCurrentCredit(userID, id int) (CustomerBillView, error) {
	return getCustomerBill(userID, id, true)
}

func getCustomerBill(userID, id int, includeCurrentCredit bool) (CustomerBillView, error) {
	var view CustomerBillView
	err := withCustomerBillSnapshot(func(tx *gorm.DB) error {
		var err error
		view, err = readCustomerBill(tx, userID, id)
		if err != nil {
			return err
		}
		user, err := findCustomerBillAccount(tx, userID)
		if err != nil {
			return err
		}
		_, view.PaymentsPending, err = readCustomerBillPaymentStatus(tx, user)
		if err != nil || !includeCurrentCredit || user.Id == 0 {
			return err
		}
		rate, err := customerBillCNYPerQuota()
		if err == nil {
			view.CurrentCredit = &CustomerBillCredit{
				Limit: user.CreditLimit, Available: user.availableCreditQuota(), CNYPerQuota: rate,
			}
		}
		return nil
	})
	return view, err
}

func readCustomerBill(db *gorm.DB, userID, id int) (CustomerBillView, error) {
	view := CustomerBillView{Payments: make([]CustomerBillPayment, 0)}
	if err := db.Where("user_id = ?", userID).First(&view.CustomerBill, id).Error; err != nil {
		return CustomerBillView{}, err
	}
	var balances struct {
		AdjustmentQuota       int64
		AdjustmentCreditQuota int64
	}
	if err := db.Model(&CustomerBillEvent{}).Where("bill_id = ?", id).Select(
		"COALESCE(SUM(CASE WHEN id > ? THEN quota ELSE 0 END), 0) AS adjustment_quota, COALESCE(SUM(CASE WHEN id > ? THEN credit_quota ELSE 0 END), 0) AS adjustment_credit_quota",
		view.LastEventID, view.LastEventID).Scan(&balances).Error; err != nil {
		return CustomerBillView{}, err
	}
	view.AdjustmentQuota, view.AdjustmentCreditQuota = balances.AdjustmentQuota, balances.AdjustmentCreditQuota
	cash, err := customerBillCashBalances(db, []int{id}, 0, nil)
	if err != nil {
		return CustomerBillView{}, err
	}
	view.OutstandingCNY, view.OutstandingQuota, err = cash[id].display(view.CustomerBill)
	if err != nil {
		return CustomerBillView{}, err
	}

	view.DueAtIssueCNY, err = view.OriginalDueCNY()
	if err != nil {
		return CustomerBillView{}, err
	}
	payments := db.Table("customer_bill_allocations AS a").Select(`COALESCE(f.receipt_id, f.id) AS fund_entry_id, f.created_at, f.source,
		SUM(a.quota) AS quota, COALESCE(SUM(a.applied_fen), 0) AS applied_fen,
		SUM(CASE WHEN a.applied_fen IS NOT NULL THEN a.quota ELSE 0 END) AS priced_quota`).
		Joins("JOIN customer_bill_events AS e ON e.id = a.event_id").Joins("JOIN fund_entries AS f ON f.id = a.fund_entry_id").
		Where("e.bill_id = ?", id)
	if view.CarriedDebtQuota > 0 {
		// Only the outstanding balance of older charges was brought forward.
		payments = payments.Where("(e.period_at >= ? OR f.id > ?)", view.Start, view.CarryFundEntryCutoff)
	}
	if err := payments.Group("COALESCE(f.receipt_id, f.id), f.created_at, f.source").Order("f.created_at, fund_entry_id").Scan(&view.Payments).Error; err != nil {
		return CustomerBillView{}, err
	}
	if err := view.setCustomerBillPaymentAmounts(); err != nil {
		return CustomerBillView{}, err
	}
	view.HistoricalOutstandingQuota, err = customerBillHistoricalOutstanding(db, view.UserID)
	return view, err
}

func StreamCustomerBillEvents(ctx context.Context, bill CustomerBill, emit func(CustomerBillEvent) error) error {
	var batch []CustomerBillEvent
	query := DB.WithContext(ctx).Where("bill_id = ? AND id <= ?", bill.Id, bill.LastEventID)
	if bill.CarriedDebtQuota > 0 {
		query = query.Where("period_at >= ?", bill.Start)
	}
	return query.FindInBatches(&batch, 500, func(_ *gorm.DB, _ int) error {
		for _, event := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := emit(event); err != nil {
				return err
			}
		}
		return nil
	}).Error
}
