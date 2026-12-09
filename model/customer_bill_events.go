package model

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func customerBillKey(reference, kind string) string {
	digest := sha256.Sum256([]byte(kind + "\x00" + reference))
	return hex.EncodeToString(digest[:])
}

func recordCustomerBillCharge(tx *gorm.DB, userID, actual, credit int, walletDebt int64, usage CustomerBillUsage) error {
	if usage.Reference == "" {
		usage.Reference = common.GetUUID()
	}
	if usage.ModelName == "" {
		usage.ModelName = "Unspecified model"
	}
	if usage.OccurredAt == 0 {
		usage.OccurredAt = common.GetTimestamp()
	}
	eventKey := customerBillKey(usage.Reference, customerBillCharge)
	usage.Reference = limitCustomerBillText(usage.Reference, 191)
	usage.ModelName = limitCustomerBillText(usage.ModelName, 255)
	usage.TokenName = limitCustomerBillText(usage.TokenName, 255)
	usage.GroupName = limitCustomerBillText(usage.GroupName, 64)
	event := CustomerBillEvent{UserID: userID, EventKey: eventKey, Kind: customerBillCharge, PeriodAt: usage.OccurredAt,
		Quota: int64(actual), CreditQuota: int64(credit), RemainingQuota: int64(credit),
		WalletDebtQuota: walletDebt, Requests: 1, CustomerBillUsage: usage}
	if usage.Adjustment {
		event.Requests = 0
	}
	if usage.ParentReference != "" {
		parent, err := findCustomerBillOrigin(tx, userID, usage.ParentReference)
		if err != nil {
			return err
		}
		if parent.Id > 0 {
			event.ParentID, event.BillID, event.PeriodAt = parent.Id, parent.BillID, parent.PeriodAt
		} else {
			// The task predates billing. Use its first tracked adjustment as
			// the origin for later adjustments, leaving its old cost in opening debt.
			event.EventKey = customerBillKey(usage.ParentReference, customerBillCharge)
			event.LegacyOrigin = true
		}
	}
	return tx.Create(&event).Error
}

func findCustomerBillOrigin(tx *gorm.DB, userID int, reference string) (CustomerBillEvent, error) {
	var event CustomerBillEvent
	if reference == "" {
		return event, nil
	}
	err := tx.Where("user_id = ? AND event_key = ?", userID, customerBillKey(reference, customerBillCharge)).Limit(1).Find(&event).Error
	return event, err
}

// Refunding a task releases credit still attributed to that task. The usage
// correction reduces the original period's receivable, independently of cash.
func recordCustomerBillRefund(tx *gorm.DB, userID, refund, priorCredit int, usage CustomerBillUsage) (int64, error) {
	parent, err := findCustomerBillOrigin(tx, userID, usage.ParentReference)
	if err != nil {
		return 0, err
	}
	usage.OccurredAt = common.GetTimestamp()
	if usage.Reference == "" {
		usage.Reference = common.GetUUID()
	}
	remaining := int64(refund)
	limit := int64(max(priorCredit, 0))
	var released int64
	if parent.Id > 0 {
		var recorded struct {
			Quota, Credit, Wallet int64
		}
		taskEvents := tx.Where("user_id = ?", userID).Where("id = ? OR parent_id = ?", parent.Id, parent.Id)
		if err := taskEvents.Session(&gorm.Session{}).Model(&CustomerBillEvent{}).Select(
			"COALESCE(SUM(quota), 0) AS quota, COALESCE(SUM(credit_quota), 0) AS credit, COALESCE(SUM(wallet_debt_quota), 0) AS wallet").
			Scan(&recorded).Error; err != nil {
			return 0, err
		}
		tracked := min(remaining, max(recorded.Quota, 0))
		credit := min(tracked, max(recorded.Credit, 0))
		wallet := min(tracked-credit, max(recorded.Wallet, 0))
		released, err = releaseCustomerBillCredit(taskEvents, min(credit, limit))
		if err != nil {
			return 0, err
		}
		if tracked > 0 {
			usage.ModelName = parent.ModelName
			event := CustomerBillEvent{UserID: userID, EventKey: customerBillKey(usage.Reference, customerBillRefund), Kind: customerBillRefund,
				ParentID: parent.Id, BillID: parent.BillID, PeriodAt: parent.PeriodAt, Quota: -tracked, CreditQuota: -credit,
				WalletDebtQuota: -wallet, CustomerBillUsage: usage}
			if err := tx.Create(&event).Error; err != nil {
				return 0, err
			}
			remaining -= tracked
		}
	}
	if remaining == 0 {
		return released, nil
	}
	opening := tx.Where("user_id = ? AND kind = ?", userID, customerBillOpening)
	historical, err := releaseCustomerBillCredit(opening, min(remaining, limit-released))
	if err != nil {
		return 0, err
	}
	event := CustomerBillEvent{UserID: userID, EventKey: customerBillKey(usage.Reference+":historical", customerBillRefund), Kind: customerBillRefund,
		Quota: -remaining, CreditQuota: -historical, CustomerBillUsage: usage}
	return released + historical, tx.Create(&event).Error
}

func releaseCustomerBillCredit(query *gorm.DB, limit int64) (int64, error) {
	if limit <= 0 {
		return 0, nil
	}
	var charges []CustomerBillEvent
	if err := query.Session(&gorm.Session{}).Where("remaining_quota > 0").Order("id DESC").
		Select("id", "remaining_quota").Find(&charges).Error; err != nil {
		return 0, err
	}
	var released int64
	for _, charge := range charges {
		portion := min(limit-released, charge.RemainingQuota)
		if err := query.Session(&gorm.Session{NewDB: true}).Model(&charge).
			UpdateColumn("remaining_quota", charge.RemainingQuota-portion).Error; err != nil {
			return 0, err
		}
		released += portion
		if released == limit {
			break
		}
	}
	return released, nil
}

func limitCustomerBillText(value string, limit int) string {
	count := 0
	for index := range value {
		if count == limit {
			return value[:index]
		}
		count++
	}
	return value
}

func customerBillUnallocatedReceipts(tx *gorm.DB, user User) ([]FundEntry, int64, error) {
	var opening CustomerBillEvent
	if err := tx.Select("opening_fund_entry_id").Where("user_id = ? AND event_key = ?", user.Id, customerBillOpening).
		Limit(1).Find(&opening).Error; err != nil {
		return nil, 0, err
	}
	receiptID := clause.Column{Table: tx.NamingStrategy.TableName("FundEntry"), Name: "id"}
	allocated := tx.Model(&CustomerBillAllocation{}).Select("1").Where(clause.Eq{
		Column: clause.Column{Name: "fund_entry_id"}, Value: receiptID,
	})
	receipts := tx.Where("user_id = ? AND account = ? AND kind = ? AND quota_delta < 0", user.Id, FundAccountCredit, FundKindARSettle).
		Where("credit_attribution_complete = ?", false).
		Where("NOT EXISTS (?)", allocated)

	if opening.OpeningFundEntryID == nil {
		// Accounts enabled before the cutoff was stored can already have allocations.
		receipts = receipts.Where("created_at >= ?", user.CustomerBillingStartedAt)
	} else {
		receipts = receipts.Where("id > ?", *opening.OpeningFundEntryID)
	}
	var entries []FundEntry
	if err := receipts.Select("id", "user_id", "quota_delta", "cash_fen", "created_at", "receipt_id").Order("id").Find(&entries).Error; err != nil {
		return nil, 0, err
	}
	var pending int64
	for _, entry := range entries {
		if entry.QuotaDelta < pending-math.MaxInt64 {
			return nil, 0, ErrCustomerBillBalance
		}
		pending -= entry.QuotaDelta
	}
	return entries, pending, nil
}

// Repair the provenance of previously posted credit repayments under the
// account lock. Cash matching is queued and runs independently.
func reconcileCustomerCreditAttribution(tx *gorm.DB, user User, checkBalance bool) error {
	if user.CustomerBillingStartedAt == 0 {
		return nil
	}
	entries, pending, err := customerBillUnallocatedReceipts(tx, user)
	if err != nil {
		return err
	}
	if len(entries) == 0 && !checkBalance {
		return nil
	}
	outstanding, err := customerBillUnpaidCredit(tx, user.Id)
	if err != nil {
		return err
	}
	// A gap could belong to an older period. Only replay receipts when the
	// recorded usage and previous receipts explain the account balance.
	if outstanding-pending != int64(user.CreditUsed) {
		return ErrCustomerBillBalance
	}
	for _, entry := range entries {
		if entry.CreatedAt <= 0 {
			return ErrCustomerBillBalance
		}
		applied, err := applyCustomerCreditRepayment(tx, user.Id, -entry.QuotaDelta, entry.CreatedAt)
		if err != nil {
			return err
		}
		if applied != -entry.QuotaDelta {
			return ErrCustomerBillBalance
		}
		receipt := entry
		if entry.ReceiptID != nil {
			var original FundEntry
			if err := tx.Select("receipt_cash_fen").First(&original, *entry.ReceiptID).Error; err != nil {
				return err
			}
			if original.ReceiptCashFen != nil {
				receipt.Id, receipt.CashFen = *entry.ReceiptID, *original.ReceiptCashFen
			}
		}
		if receipt.CashFen > 0 {
			if err := tx.Model(&FundEntry{}).Where("id = ?", receipt.Id).
				UpdateColumn("bill_cash_pending", true).Error; err != nil {
				return err
			}
		}
		if err := tx.Model(&entry).UpdateColumn("credit_attribution_complete", true).Error; err != nil {
			return err
		}
	}
	return nil
}

func customerBillUnpaidCredit(db *gorm.DB, userID int) (int64, error) {
	var unpaid int64
	err := db.Model(&CustomerBillEvent{}).Where("user_id = ? AND remaining_quota > 0", userID).
		Select("COALESCE(SUM(remaining_quota), 0)").Scan(&unpaid).Error
	return unpaid, err
}

// Read within the same snapshot as the bill so that a concurrent receipt
// cannot mix balances and allocations from different points in time.
func readCustomerBillPaymentStatus(db *gorm.DB, user User) (pending int64, review bool, err error) {
	if user.CustomerBillingStartedAt == 0 {
		return 0, false, nil
	}
	_, pending, err = customerBillUnallocatedReceipts(db, user)
	if errors.Is(err, ErrCustomerBillBalance) {
		return 0, true, nil
	}
	if err != nil || pending > 0 {
		return pending, pending > 0, err
	}
	outstanding, err := customerBillUnpaidCredit(db, user.Id)
	if err != nil || outstanding != int64(user.CreditUsed) {
		return 0, outstanding != int64(user.CreditUsed), err
	}
	review, err = hasPendingCustomerBillCash(pendingCustomerBillCash(db).Where("user_id = ?", user.Id))
	return 0, review, err
}
