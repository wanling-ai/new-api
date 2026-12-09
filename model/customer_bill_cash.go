package model

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func (bill CustomerBill) currencyRate() (decimal.Decimal, error) {
	rate, err := decimal.NewFromString(bill.CNYPerQuota)
	if err != nil || !rate.IsPositive() {
		return decimal.Zero, ErrCustomerBillCurrency
	}
	return rate, nil
}

func customerBillFaceFen(rate decimal.Decimal, quota int64) decimal.Decimal {
	if quota <= 0 {
		return decimal.Zero
	}
	return decimal.Max(decimal.NewFromInt(1), rate.Mul(decimal.NewFromInt(quota)).Shift(2).Round(0))
}

func (bill CustomerBill) OriginalDueCNY() (string, error) {
	if bill.OriginalDueFen != nil {
		return decimal.NewFromInt(*bill.OriginalDueFen).Shift(-2).StringFixed(2), nil
	}
	rate, err := bill.currencyRate()
	if err != nil {
		return "", err
	}
	credit := customerBillFaceFen(rate, bill.OriginalDueQuota-bill.OriginalWalletDueQuota)
	wallet := customerBillFaceFen(rate, bill.OriginalWalletDueQuota)
	return credit.Add(wallet).Shift(-2).StringFixed(2), nil
}

type customerBillCashBalance struct {
	BillID        int
	Principal     int64
	AppliedFen    int64
	UnpricedQuota int64
}

func (balance customerBillCashBalance) paidFen(rate decimal.Decimal) decimal.Decimal {
	return decimal.NewFromInt(balance.AppliedFen).Add(rate.Mul(decimal.NewFromInt(balance.UnpricedQuota)).Shift(2).Round(0))
}

func (balance customerBillCashBalance) dueFen(rate decimal.Decimal) decimal.Decimal {
	return decimal.Max(decimal.Zero, customerBillFaceFen(rate, balance.Principal).Sub(balance.paidFen(rate)))
}

func (balance customerBillCashBalance) display(bill CustomerBill) (string, int64, error) {
	rate, err := bill.currencyRate()
	if err != nil {
		return "", 0, err
	}
	fen := balance.dueFen(rate)
	return fen.Shift(-2).StringFixed(2), fen.Div(rate.Shift(2)).Ceil().IntPart(), nil
}

// Historical quota-only applications retain their original statement value.
// New receipts always populate AppliedFen with verified cash.
const customerBillAppliedSums = `COALESCE(SUM(a.applied_fen), 0) AS applied_fen,
	COALESCE(SUM(CASE WHEN a.applied_fen IS NULL THEN a.quota ELSE 0 END), 0) AS unpriced_quota`

func customerBillCashBalances(db *gorm.DB, ids []int, before int64, cutoff *int) (map[int]customerBillCashBalance, error) {
	balances := make(map[int]customerBillCashBalance, len(ids))
	var rows []customerBillCashBalance
	events := db.Model(&CustomerBillEvent{}).Where("bill_id IN ?", ids)
	if cutoff != nil {
		events = events.Where("id <= ?", *cutoff)
	} else if before > 0 {
		events = events.Where("occurred_at < ?", before)
	}
	if err := events.Group("bill_id").Select("bill_id, SUM(credit_quota + wallet_debt_quota) AS principal").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		balances[row.BillID] = row
	}
	rows = nil
	if err := db.Table("customer_bill_allocations AS a").
		Joins("JOIN customer_bill_events AS e ON e.id = a.event_id").
		Joins("JOIN customer_bills AS b ON b.id = e.bill_id").
		Joins("JOIN fund_entries AS f ON f.id = a.fund_entry_id").
		Where("e.bill_id IN ?", ids).
		Where("(b.carried_debt_quota = 0 OR e.period_at >= ? OR f.id > b.carry_fund_entry_cutoff)", clause.Column{Table: "b", Name: "start"}).
		Group("e.bill_id").Select("e.bill_id, " + customerBillAppliedSums).Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		row.Principal = balances[row.BillID].Principal
		balances[row.BillID] = row
	}
	return balances, nil
}

func (view *CustomerBillView) setCustomerBillPaymentAmounts() error {
	rate, err := view.currencyRate()
	if err != nil {
		return err
	}
	total := decimal.Zero
	for i := range view.Payments {
		payment := &view.Payments[i]
		amount := decimal.NewFromInt(payment.AppliedFen).Shift(-2).
			Add(rate.Mul(decimal.NewFromInt(payment.Quota - payment.PricedQuota)))
		payment.AppliedCNY = amount.StringFixed(2)
		if payment.Quota == 0 {
			payment.Quota = amount.Div(rate).Floor().IntPart()
		}
		total = total.Add(amount)
	}
	total = total.Round(2)
	view.RepaidQuota = total.Div(rate).Floor().IntPart()
	before := rate.Mul(decimal.NewFromInt(view.RepaidAtIssueQuota)).Round(2)
	if view.RepaidAtIssueCNY != "" {
		before, err = decimal.NewFromString(view.RepaidAtIssueCNY)
		if err != nil {
			return err
		}
	}
	view.RepaidAtIssueCNY = before.StringFixed(2)
	view.RepaidCNY = total.StringFixed(2)
	view.RepaidAfterIssueCNY = total.Sub(before).StringFixed(2)
	return nil
}

func receiptProportionalFen(entry FundEntry, quota int64) int64 {
	return decimal.NewFromInt(entry.CashFen).Mul(decimal.NewFromInt(quota)).
		DivRound(decimal.NewFromInt(entry.QuotaDelta), 0).IntPart()
}

// The account lock serializes applications with issuing bills and other receipts.
// An issued bill uses one of its events to associate the receipt with that period.
func applyCustomerBillReceipt(tx *gorm.DB, receipt FundEntry, before int64) error {
	left := receipt.CashFen
	if left <= 0 {
		return nil
	}
	previous := make(map[int]CustomerBillAllocation)
	if before > 0 {
		var existing []CustomerBillAllocation
		if err := tx.Where("fund_entry_id = ?", receipt.Id).Find(&existing).Error; err != nil {
			return err
		}
		for _, application := range existing {
			if application.AppliedFen != nil {
				left -= *application.AppliedFen
				previous[application.EventID] = application
			}
		}
		if left <= 0 {
			return nil
		}
	}
	query := tx.Where("user_id = ?", receipt.UserId)
	if before > 0 && receipt.BillCashEventCutoff == nil {
		// Legacy receipts can be recovered long after intake. For new queued
		// receipts, issuance drains pending payments under the account lock.
		query = query.Where("issued_at <= ?", before)
	}
	var bills []CustomerBill
	if err := query.Select("id", "last_event_id", "cny_per_quota").
		Order(clause.OrderByColumn{Column: clause.Column{Name: "start"}}).Order("id ASC").Find(&bills).Error; err != nil {
		return err
	}
	var applications []CustomerBillAllocation
	if len(bills) > 0 {
		ids := make([]int, len(bills))
		for i, bill := range bills {
			ids[i] = bill.Id
		}
		balances, err := customerBillCashBalances(tx, ids, before, receipt.BillCashEventCutoff)
		if err != nil {
			return err
		}
		for _, bill := range bills {
			rate, err := bill.currencyRate()
			if err != nil {
				return err
			}
			fen := decimal.Min(decimal.NewFromInt(left), balances[bill.Id].dueFen(rate)).IntPart()
			if fen > 0 {
				applications = append(applications, CustomerBillAllocation{EventID: bill.LastEventID, FundEntryID: receipt.Id, AppliedFen: &fen})
				left -= fen
			}
			if left == 0 {
				break
			}
		}
	}
	// A receipt can also cover usage already incurred in a period awaiting issue.
	// A remainder after all such usage stays unapplied.
	if left > 0 {
		if err := applyUnissuedBillReceipt(tx, receipt, before, left, &applications); err != nil {
			return err
		}
	}
	inserts := applications[:0]
	for _, application := range applications {
		existing, found := previous[application.EventID]
		if !found {
			inserts = append(inserts, application)
			continue
		}
		if err := tx.Model(&existing).UpdateColumn("applied_fen", *existing.AppliedFen+*application.AppliedFen).Error; err != nil {
			return err
		}
	}
	if len(inserts) == 0 {
		return nil
	}
	return tx.CreateInBatches(inserts, 200).Error
}

func applyUnissuedBillReceipt(tx *gorm.DB, receipt FundEntry, before, left int64, applications *[]CustomerBillAllocation) error {
	var from int64
	var rate decimal.Decimal
	for left > 0 {
		query := tx.Model(&CustomerBillEvent{}).
			Where("user_id = ? AND bill_id = 0 AND period_at > 0 AND period_at >= ?", receipt.UserId, from)
		if receipt.BillCashEventCutoff != nil {
			query = query.Where("id <= ?", *receipt.BillCashEventCutoff)
		} else if before > 0 {
			query = query.Where("occurred_at < ?", before)
		}
		var earliest int64
		if err := query.Select("COALESCE(MIN(period_at), 0)").Scan(&earliest).Error; err != nil || earliest == 0 {
			return err
		}
		start := CustomerBillMonthStart(time.Unix(earliest, 0))
		from = start.AddDate(0, 1, 0).Unix()
		period := query.Where("period_at >= ? AND period_at < ?", start.Unix(), from)
		var facts struct {
			ID        int
			Principal int64
		}
		if err := period.Session(&gorm.Session{}).Select(
			"MAX(id) AS id, COALESCE(SUM(credit_quota + wallet_debt_quota), 0) AS principal").Scan(&facts).Error; err != nil {
			return err
		}
		if facts.Principal <= 0 {
			continue
		}
		var balance customerBillCashBalance
		if err := tx.Table("customer_bill_allocations AS a").Where("a.event_id IN (?)", period.Select("id")).
			Select(customerBillAppliedSums).Scan(&balance).Error; err != nil {
			return err
		}
		balance.Principal = facts.Principal
		if rate.IsZero() {
			var err error
			rate, err = customerBillCNYPerQuota()
			if err != nil {
				return err
			}
		}
		fen := decimal.Min(decimal.NewFromInt(left), balance.dueFen(rate)).IntPart()
		if fen > 0 {
			*applications = append(*applications, CustomerBillAllocation{EventID: facts.ID, FundEntryID: receipt.Id, AppliedFen: &fen})
			left -= fen
		}
	}
	return nil
}

func applyCustomerCreditRepayment(tx *gorm.DB, userID int, quota, before int64) (int64, error) {
	if quota <= 0 {
		return 0, nil
	}
	query := tx.Where("user_id = ? AND remaining_quota > 0", userID)
	if before > 0 {
		query = query.Where("occurred_at < ?", before)
	}
	var events []CustomerBillEvent
	if err := query.Select("id", "remaining_quota").Order("period_at ASC, id ASC").Find(&events).Error; err != nil {
		return 0, err
	}
	var applied int64
	full := make([]int, 0, len(events))
	for _, event := range events {
		repaid := min(quota-applied, event.RemainingQuota)
		if repaid == event.RemainingQuota {
			full = append(full, event.Id)
		} else if err := tx.Model(&event).UpdateColumn("remaining_quota", event.RemainingQuota-repaid).Error; err != nil {
			return 0, err
		}
		applied += repaid
		if applied == quota {
			break
		}
	}
	for ids := range slices.Chunk(full, 200) {
		if err := tx.Model(&CustomerBillEvent{}).Where("id IN ?", ids).UpdateColumn("remaining_quota", 0).Error; err != nil {
			return 0, err
		}
	}
	return applied, nil
}

func syncWalletAfterAccountCommit(userID, walletDelta int, operation string) {
	syncWalletQuotaCache(userID, walletDelta, operation)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := retryCustomerBillCashForUser(ctx, userID); err != nil {
		common.SysError(fmt.Sprintf("customer %d bill cash application remains pending: %v", userID, err))
	}
}

func retryCustomerBillCashForUser(ctx context.Context, userID int) error {
	pending, err := hasPendingCustomerBillCash(pendingCustomerBillCash(DB.WithContext(ctx)).Where("user_id = ?", userID))
	if err != nil || !pending {
		return err
	}
	return DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(query).Select("id").Take(&user).Error; err != nil {
			return err
		}
		return applyPendingCustomerBillCash(tx, userID)
	})
}

// The account lock serializes processing and bill issuance. If allocation
// fails, the pending markers and their applications roll back together.
func applyPendingCustomerBillCash(tx *gorm.DB, userID int) error {
	var receipts []FundEntry
	if err := pendingCustomerBillCash(tx).Select("id", "user_id", "created_at", "cash_fen", "receipt_cash_fen", "bill_cash_event_cutoff").
		Where("user_id = ?", userID).
		Order("created_at ASC, id ASC").Find(&receipts).Error; err != nil {
		return err
	}
	for _, receipt := range receipts {
		if receipt.ReceiptCashFen != nil {
			receipt.CashFen = *receipt.ReceiptCashFen
		}
		if err := applyCustomerBillReceipt(tx, receipt, receipt.CreatedAt); err != nil {
			return err
		}
		if err := tx.Model(&receipt).UpdateColumn("bill_cash_pending", false).Error; err != nil {
			return err
		}
	}
	return nil
}

func pendingCustomerBillCash(db *gorm.DB) *gorm.DB {
	return db.Model(&FundEntry{}).Where("bill_cash_pending = ?", true)
}

func hasPendingCustomerBillCash(query *gorm.DB) (bool, error) {
	var receipt FundEntry
	err := query.Select("id").Limit(1).Find(&receipt).Error
	return receipt.Id != 0, err
}

func HasPendingCustomerBillCash() (bool, error) {
	return hasPendingCustomerBillCash(pendingCustomerBillCash(DB))
}

// RetryPendingCustomerBillCash only touches accounts with a posted receipt
// awaiting allocation. A failing account does not delay the other accounts.
func RetryPendingCustomerBillCash(ctx context.Context) error {
	db := DB.WithContext(ctx)
	pendingUsers := pendingCustomerBillCash(db).Distinct("user_id")
	var users []User
	var failed error
	result := db.Select("id").Where("id IN (?)", pendingUsers).FindInBatches(&users, 200, func(_ *gorm.DB, _ int) error {
		for _, user := range users {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := retryCustomerBillCashForUser(ctx, user.Id); err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				failed = errors.Join(failed, fmt.Errorf("customer %d: %w", user.Id, err))
			}
		}
		return nil
	})
	return errors.Join(failed, result.Error)
}
