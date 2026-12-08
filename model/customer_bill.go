package model

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"sort"
	"strconv"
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
	ErrCustomerBillEmpty    = errors.New("no settled usage in the bill period")
	ErrCustomerBillBalance  = errors.New("customer bill credit does not match the account balance")
	ErrCustomerBillCurrency = errors.New("a positive CNY conversion rate is required")
	ErrCustomerBillChanged  = errors.New("customer bill preview changed")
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
	CashRemainderFen   string `json:"-" gorm:"size:96"`
	Requests           int64  `json:"requests"`
	OpeningFundEntryID *int   `json:"-"`
	CustomerBillUsage  `gorm:"embedded"`
}

type CustomerBillAllocation struct {
	Id            int    `json:"id"`
	EventID       int    `json:"event_id" gorm:"uniqueIndex:idx_cba_event_receipt,priority:1"`
	FundEntryID   int    `json:"fund_entry_id" gorm:"uniqueIndex:idx_cba_event_receipt,priority:2;index"`
	Quota         int64  `json:"quota,string"`
	AppliedFen    *int64 `json:"-"`
	ReceiptQuota  *int64 `json:"-"`
	ReturnedQuota *int64 `json:"-"`
	ReceiptFen    string `json:"-" gorm:"size:96"`
	ReturnedFen   string `json:"-" gorm:"size:96"`
}

type CustomerBillLine struct {
	ModelName    string `json:"model_name"`
	Requests     int64  `json:"requests"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	CacheRead    int64  `json:"cache_read"`
	CacheWrite   int64  `json:"cache_write"`
	Images       int64  `json:"images"`
	Seconds      int64  `json:"seconds"`
	Quota        int64  `json:"quota,string"`
	CreditQuota  int64  `json:"credit_quota,string"`
	WalletQuota  int64  `json:"wallet_quota,string"`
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
	CNYPerQuota            string             `json:"cny_per_quota" gorm:"size:64"`
	LastEventID            int                `json:"-"`
	OriginalDueQuota       int64              `json:"original_due_quota,string"`
	RepaidAtIssueQuota     int64              `json:"repaid_at_issue_quota,string"`
	RepaidAtIssueCNY       string             `json:"repaid_at_issue_cny,omitempty" gorm:"size:96"`
	HistoricalAtIssueQuota int64              `json:"historical_at_issue_quota,string"`
	EarlierAtIssueQuota    int64              `json:"earlier_at_issue_quota,string"`
	CreditLimitAtIssue     int                `json:"credit_limit_at_issue"`
	CreditAvailableAtIssue int                `json:"credit_available_at_issue"`
	Totals                 CustomerBillLine   `json:"totals" gorm:"serializer:json;type:text"`
	Lines                  []CustomerBillLine `json:"lines" gorm:"serializer:json;type:text"`
}

type CustomerBillPayment struct {
	FundEntryID int    `json:"fund_entry_id"`
	CreatedAt   int64  `json:"created_at"`
	Source      string `json:"source"`
	Quota       int64  `json:"quota,string"`
	AppliedCNY  string `json:"applied_cny"`
	AppliedFen  *int64 `json:"-"`
}

type CustomerBillView struct {
	CustomerBill
	Revision                   string                `json:"revision,omitempty"`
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

func CustomerBillDate(value string) (time.Time, error) {
	return time.ParseInLocation(time.DateOnly, value, customerBillTimezone)
}

func customerBillCNYPerQuota() (string, error) {
	rate, units := operation_setting.USDExchangeRate, common.QuotaPerUnit
	if rate <= 0 || math.IsNaN(rate) || math.IsInf(rate, 0) || units <= 0 || math.IsNaN(units) || math.IsInf(units, 0) {
		return "", ErrCustomerBillCurrency
	}
	converted := decimal.NewFromFloat(rate).DivRound(decimal.NewFromFloat(units), 24)
	if !converted.IsPositive() {
		return "", ErrCustomerBillCurrency
	}
	return converted.String(), nil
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

func GetCustomerBillingStatus(userID int) (CustomerBillingStatus, error) {
	pending, review, err := refreshCustomerBillPayments(userID)
	if err != nil {
		return CustomerBillingStatus{}, err
	}
	var user User
	if err := DB.Select("customer_billing_started_at", "credit_limit", "credit_used").First(&user, userID).Error; err != nil {
		return CustomerBillingStatus{}, err
	}
	rate, err := customerBillCNYPerQuota()
	if err != nil {
		return CustomerBillingStatus{}, err
	}
	opening, err := customerBillHistoricalOutstanding(DB, userID)
	return CustomerBillingStatus{StartedAt: user.CustomerBillingStartedAt, HistoricalOutstandingQuota: opening,
		PendingRepaymentQuota: pending, PaymentsPending: review, CreditLimit: user.CreditLimit, CreditUsed: user.CreditUsed, CNYPerQuota: rate}, err
}

func customerBillHistoricalOutstanding(db *gorm.DB, userID int) (int64, error) {
	var quota int64
	err := db.Model(&CustomerBillEvent{}).Where("user_id = ? AND kind = ?", userID, customerBillOpening).
		Select("COALESCE(SUM(remaining_quota), 0)").Scan(&quota).Error
	return quota, err
}

func ListCustomerBills(userID, limit, offset int) ([]CustomerBillListItem, int64, error) {
	_, review, err := refreshCustomerBillPayments(userID)
	if err != nil {
		return nil, 0, err
	}
	var items []CustomerBillListItem
	var total int64
	err = withCustomerBillSnapshot(func(tx *gorm.DB) error {
		var err error
		items, total, err = readCustomerBillList(tx, userID, limit, offset, review)
		return err
	})
	return items, total, err
}

func readCustomerBillList(db *gorm.DB, userID, limit, offset int, pending bool) ([]CustomerBillListItem, int64, error) {
	query := db.Model(&CustomerBill{}).Where("user_id = ?", userID)
	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	rows := make([]CustomerBill, 0)
	if err := query.Omit("lines").Order("start DESC, id DESC").Limit(limit).Offset(offset).Find(&rows).Error; err != nil {
		return nil, 0, err
	}
	items := make([]CustomerBillListItem, len(rows))
	if len(rows) == 0 {
		return items, total, nil
	}
	ids := make([]int, len(rows))
	for i, bill := range rows {
		ids[i] = bill.Id
		items[i].CustomerBill = bill
		items[i].PaymentsPending = pending
	}
	var balances []struct {
		BillID           int
		OutstandingQuota int64
	}
	if err := db.Model(&CustomerBillEvent{}).Where("bill_id IN ?", ids).Group("bill_id").
		Select("bill_id, SUM(remaining_quota) outstanding_quota").Scan(&balances).Error; err != nil {
		return nil, 0, err
	}
	quotas := make(map[int]int64, len(balances))
	for _, balance := range balances {
		quotas[balance.BillID] = balance.OutstandingQuota
	}
	offsets, err := customerBillOffsets(db, ids)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		items[i].OutstandingQuota = quotas[items[i].Id]
		amount, err := items[i].payableCNY(items[i].OutstandingQuota, offsets[items[i].Id])
		if err != nil {
			return nil, 0, err
		}
		items[i].OutstandingCNY = amount
	}
	return items, total, nil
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

func PreviewCustomerBill(userID int, period CustomerBillPeriod) (CustomerBillView, error) {
	_, review, err := refreshCustomerBillPayments(userID)
	if err != nil {
		return CustomerBillView{}, err
	}
	var view CustomerBillView
	err = withCustomerBillSnapshot(func(tx *gorm.DB) error {
		var user User
		if err := tx.Select("id", "username", "quota", "credit_limit", "credit_used", "customer_billing_started_at").First(&user, userID).Error; err != nil {
			return err
		}
		var err error
		view, err = collectCustomerBill(tx, user, period)
		return err
	})
	view.PaymentsPending = review
	return view, err
}

func withCustomerBillSnapshot(read func(*gorm.DB) error) error {
	if common.MainDatabaseType() == common.DatabaseTypeSQLite {
		return DB.Transaction(read)
	}
	return DB.Transaction(read, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
}

func collectCustomerBill(db *gorm.DB, user User, period CustomerBillPeriod) (CustomerBillView, error) {
	if err := validateCustomerBillPeriod(period, user.CustomerBillingStartedAt); err != nil {
		return CustomerBillView{}, err
	}
	var overlapping int64
	if err := db.Model(&CustomerBill{}).Where("user_id = ?", user.Id).
		Where(clause.Lt{Column: clause.Column{Name: "start"}, Value: period.End}).
		Where(clause.Gt{Column: clause.Column{Name: "end"}, Value: period.Start}).Count(&overlapping).Error; err != nil {
		return CustomerBillView{}, err
	}
	if overlapping > 0 {
		return CustomerBillView{}, ErrCustomerBillOverlap
	}
	rate, err := customerBillCNYPerQuota()
	if err != nil {
		return CustomerBillView{}, err
	}
	view := CustomerBillView{CustomerBill: CustomerBill{UserID: user.Id, Username: user.Username, Start: period.Start,
		End: period.End, Due: period.Due, CNYPerQuota: rate, Lines: make([]CustomerBillLine, 0), CreditLimitAtIssue: user.CreditLimit,
		CreditAvailableAtIssue: max(0, user.CreditLimit-user.CreditUsed+min(0, user.Quota))}, Payments: make([]CustomerBillPayment, 0)}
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
			view.Totals.add(event)
			view.OriginalDueQuota += event.RemainingQuota
			view.LastEventID = max(view.LastEventID, event.Id)
		}
		return nil
	})
	if result.Error != nil {
		return CustomerBillView{}, result.Error
	}
	for _, line := range lines {
		view.Lines = append(view.Lines, *line)
	}
	sort.Slice(view.Lines, func(i, j int) bool { return view.Lines[i].ModelName < view.Lines[j].ModelName })
	view.OutstandingQuota = view.OriginalDueQuota
	view.OutstandingCNY, err = view.OriginalDueCNY()
	if err != nil {
		return CustomerBillView{}, err
	}
	view.DueAtIssueCNY = view.OutstandingCNY
	view.RepaidQuota = view.Totals.CreditQuota - view.OriginalDueQuota
	view.RepaidAtIssueQuota = view.RepaidQuota
	view.RepaidAtIssueCNY, err = customerBillRepaidBeforeIssue(db, view)
	if err != nil {
		return CustomerBillView{}, err
	}
	view.RepaidCNY = view.RepaidAtIssueCNY
	view.RepaidAfterIssueCNY = "0.00"
	view.HistoricalOutstandingQuota, err = customerBillHistoricalOutstanding(db, user.Id)
	if err != nil {
		return CustomerBillView{}, err
	}
	view.HistoricalAtIssueQuota = view.HistoricalOutstandingQuota
	err = db.Model(&CustomerBillEvent{}).Where("user_id = ? AND period_at < ? AND kind <> ?", user.Id, period.Start, customerBillOpening).
		Select("COALESCE(SUM(remaining_quota), 0)").Scan(&view.EarlierAtIssueQuota).Error
	if err != nil {
		return CustomerBillView{}, err
	}
	// LastEventID and the snapshot amounts together cover both new usage and
	// payments made without appending a usage event.
	data, err := common.Marshal(view.CustomerBill)
	if err != nil {
		return CustomerBillView{}, err
	}
	view.Revision = customerBillKey(strconv.Itoa(view.LastEventID)+":"+string(data), "preview")
	return view, nil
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
	line.WalletQuota = line.Quota - line.CreditQuota
}

func IssueCustomerBill(userID, operatorRole, operatorID int, period CustomerBillPeriod, revision ...string) (CustomerBillView, error) {
	var billID int
	err := DB.Transaction(func(tx *gorm.DB) error {
		userQuery, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(userQuery).Select("id", "username", "role", "quota", "credit_limit", "credit_used", "customer_billing_started_at").Take(&user).Error; err != nil {
			return err
		}
		if operatorRole != common.RoleRootUser && operatorRole <= user.Role {
			return ErrUserQuotaPermission
		}
		now := common.GetTimestamp()
		if period.End > now || period.Due <= now {
			return ErrCustomerBillPeriod
		}
		if _, err := reconcileCustomerBillPayments(tx, user); err != nil {
			return err
		}
		view, err := collectCustomerBill(tx, user, period)
		if err != nil {
			return err
		}
		if view.LastEventID == 0 {
			return ErrCustomerBillEmpty
		}
		if len(revision) > 0 && revision[0] != view.Revision {
			return ErrCustomerBillChanged
		}
		bill := view.CustomerBill
		bill.Number = "wanling-" + time.Unix(now, 0).In(customerBillTimezone).Format("200601") + "-" + common.GetUUID()[:12]
		bill.IssuedAt, bill.IssuedBy = now, operatorID
		if err := tx.Create(&bill).Error; err != nil {
			return err
		}
		if err := customerBillEvents(tx, userID, period).Where("id <= ?", bill.LastEventID).UpdateColumn("bill_id", bill.Id).Error; err != nil {
			return err
		}
		billID = bill.Id
		return nil
	})
	if err != nil {
		return CustomerBillView{}, err
	}
	return GetCustomerBill(userID, billID)
}

func GetCustomerBill(userID, id int) (CustomerBillView, error) {
	_, review, err := refreshCustomerBillPayments(userID)
	if err != nil {
		return CustomerBillView{}, err
	}
	var view CustomerBillView
	err = withCustomerBillSnapshot(func(tx *gorm.DB) error {
		var err error
		view, err = readCustomerBill(tx, userID, id)
		return err
	})
	view.PaymentsPending = review
	return view, err
}

func readCustomerBill(db *gorm.DB, userID, id int) (CustomerBillView, error) {
	view := CustomerBillView{Payments: make([]CustomerBillPayment, 0)}
	if err := db.Where("user_id = ?", userID).First(&view.CustomerBill, id).Error; err != nil {
		return CustomerBillView{}, err
	}
	var balances struct {
		OutstandingQuota      int64
		AdjustmentQuota       int64
		AdjustmentCreditQuota int64
	}
	if err := db.Model(&CustomerBillEvent{}).Where("bill_id = ?", id).Select(
		"COALESCE(SUM(remaining_quota), 0) outstanding_quota, COALESCE(SUM(CASE WHEN id > ? THEN quota ELSE 0 END), 0) adjustment_quota, COALESCE(SUM(CASE WHEN id > ? THEN credit_quota ELSE 0 END), 0) adjustment_credit_quota",
		view.LastEventID, view.LastEventID).Scan(&balances).Error; err != nil {
		return CustomerBillView{}, err
	}
	view.OutstandingQuota, view.AdjustmentQuota, view.AdjustmentCreditQuota = balances.OutstandingQuota, balances.AdjustmentQuota, balances.AdjustmentCreditQuota
	var err error
	offsets, err := customerBillOffsets(db, []int{id})
	if err != nil {
		return CustomerBillView{}, err
	}
	view.OutstandingCNY, err = view.payableCNY(view.OutstandingQuota, offsets[id])
	if err != nil {
		return CustomerBillView{}, err
	}
	view.DueAtIssueCNY, err = view.OriginalDueCNY()
	if err != nil {
		return CustomerBillView{}, err
	}
	if err := db.Table("customer_bill_allocations AS a").Select("f.id AS fund_entry_id, f.created_at, f.source, SUM(a.quota) AS quota, SUM(a.applied_fen) AS applied_fen").
		Joins("JOIN customer_bill_events AS e ON e.id = a.event_id").Joins("JOIN fund_entries AS f ON f.id = a.fund_entry_id").
		Where("e.bill_id = ?", id).Group("f.id, f.created_at, f.source").Order("f.created_at, f.id").Scan(&view.Payments).Error; err != nil {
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
	return DB.WithContext(ctx).Where("bill_id = ? AND id <= ?", bill.Id, bill.LastEventID).FindInBatches(&batch, 500, func(_ *gorm.DB, _ int) error {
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
