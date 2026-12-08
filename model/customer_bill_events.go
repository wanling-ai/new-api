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

func recordCustomerBillCharge(tx *gorm.DB, userID, actual, credit int, usage CustomerBillUsage) error {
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
		Quota: int64(actual), CreditQuota: int64(credit), RemainingQuota: int64(credit), Requests: 1, CustomerBillUsage: usage}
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

// The user's row is already locked. Only the originating task's unpaid credit
// may be reversed. Once repaid, that portion is refunded into the wallet.
func recordCustomerBillRefund(tx *gorm.DB, userID, refund, priorCredit int, usage CustomerBillUsage) (int64, int64, error) {
	parent, err := findCustomerBillOrigin(tx, userID, usage.ParentReference)
	if err != nil {
		return 0, 0, err
	}
	usage.OccurredAt = common.GetTimestamp()
	if usage.Reference == "" {
		usage.Reference = common.GetUUID()
	}
	credit := int64(max(priorCredit, 0))
	remaining := int64(refund)
	var reduced int64
	var walletAdjustment int64
	if parent.Id > 0 {
		tracked := remaining
		if parent.LegacyOrigin {
			var trackedNet int64
			if err := tx.Model(&CustomerBillEvent{}).Where("user_id = ?", userID).Where("id = ? OR parent_id = ?", parent.Id, parent.Id).
				Select("COALESCE(SUM(quota), 0)").Scan(&trackedNet).Error; err != nil {
				return 0, 0, err
			}
			tracked = min(remaining, max(0, trackedNet))
		}
		usage.ModelName = parent.ModelName
		query := tx.Where("user_id = ?", userID).Where("id = ? OR parent_id = ?", parent.Id, parent.Id)
		reduced, walletAdjustment, err = reduceCustomerBillCredit(tx, query, min(tracked, credit))
		if err != nil {
			return 0, 0, err
		}
		if tracked > 0 {
			if parent.BillID > 0 {
				paidAdjustment, err := reverseCustomerBillCash(tx, parent, tracked, tracked-reduced)
				if err != nil {
					return 0, 0, err
				}
				walletAdjustment += paidAdjustment
			}
			event := CustomerBillEvent{UserID: userID, EventKey: customerBillKey(usage.Reference, customerBillRefund), Kind: customerBillRefund,
				ParentID: parent.Id, BillID: parent.BillID, PeriodAt: parent.PeriodAt, Quota: -tracked, CreditQuota: -reduced, CustomerBillUsage: usage}
			if err := tx.Create(&event).Error; err != nil {
				return 0, 0, err
			}
		}
		remaining -= tracked
	}
	if remaining == 0 {
		return reduced, walletAdjustment, nil
	}
	opening := tx.Where("user_id = ? AND kind = ?", userID, customerBillOpening)
	historical, _, err := reduceCustomerBillCredit(tx, opening, min(remaining, credit-reduced))
	if err != nil {
		return 0, 0, err
	}
	event := CustomerBillEvent{UserID: userID, EventKey: customerBillKey(usage.Reference+":historical", customerBillRefund), Kind: customerBillRefund,
		Quota: -remaining, CreditQuota: -historical, CustomerBillUsage: usage}
	return reduced + historical, walletAdjustment, tx.Create(&event).Error
}

func reduceCustomerBillCredit(tx, query *gorm.DB, limit int64) (int64, int64, error) {
	if limit <= 0 {
		return 0, 0, nil
	}
	var charges []CustomerBillEvent
	if err := query.Where("remaining_quota > 0").Order("id DESC").Find(&charges).Error; err != nil {
		return 0, 0, err
	}
	var reduced, wallet int64
	for _, charge := range charges {
		portion := min(limit-reduced, charge.RemainingQuota)
		remaining := charge.RemainingQuota - portion
		if err := tx.Model(&charge).UpdateColumn("remaining_quota", remaining).Error; err != nil {
			return 0, 0, err
		}
		if remaining == 0 {
			restored, err := returnCustomerBillRemainder(tx, charge)
			if err != nil {
				return 0, 0, err
			}
			wallet += restored
			if wallet > common.MaxWalletQuota {
				return 0, 0, ErrWalletQuotaLimitExceeded
			}
		}
		reduced += portion
		if reduced == limit {
			break
		}
	}
	return reduced, wallet, nil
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

// Reconcile receipts that could not be matched at intake or predate atomic
// allocation. The caller holds the user row lock.
func reconcileCustomerBillPayments(tx *gorm.DB, user User) (int64, error) {
	if user.CustomerBillingStartedAt == 0 {
		return 0, nil
	}
	var opening CustomerBillEvent
	if err := tx.Select("opening_fund_entry_id").Where("user_id = ? AND event_key = ?", user.Id, customerBillOpening).
		Limit(1).Find(&opening).Error; err != nil {
		return 0, err
	}
	receiptID := clause.Column{Table: tx.NamingStrategy.TableName("FundEntry"), Name: "id"}
	allocated := tx.Model(&CustomerBillAllocation{}).Select("1").Where(clause.Eq{
		Column: clause.Column{Name: "fund_entry_id"}, Value: receiptID,
	})
	receipts := tx.Where("user_id = ? AND account = ? AND kind = ? AND quota_delta < 0", user.Id, FundAccountCredit, FundKindARSettle).
		Where("NOT EXISTS (?)", allocated)
	if opening.OpeningFundEntryID == nil {
		// Accounts enabled before the cutoff was stored can already have allocations.
		receipts = receipts.Where("created_at >= ?", user.CustomerBillingStartedAt)
	} else {
		receipts = receipts.Where("id > ?", *opening.OpeningFundEntryID)
	}
	var entries []FundEntry
	if err := receipts.Select("id", "user_id", "quota_delta", "created_at").Order("id").Find(&entries).Error; err != nil {
		return 0, err
	}
	var pending int64
	for _, entry := range entries {
		if entry.QuotaDelta < pending-math.MaxInt64 {
			return 0, ErrCustomerBillBalance
		}
		pending -= entry.QuotaDelta
	}
	outstanding, err := customerBillUnpaidCredit(tx, user.Id)
	if err != nil {
		return pending, err
	}
	// A gap could belong to an older period. Leave the receipts unallocated
	// until all debt is present, instead of applying them to newer charges.
	if outstanding-pending != int64(user.CreditUsed) {
		return pending, ErrCustomerBillBalance
	}
	for _, entry := range entries {
		if err := allocateCustomerBillPayment(tx, entry); err != nil {
			return pending, err
		}
	}
	return 0, nil
}

func customerBillUnpaidCredit(db *gorm.DB, userID int) (int64, error) {
	var unpaid int64
	err := db.Model(&CustomerBillEvent{}).Where("user_id = ? AND remaining_quota > 0", userID).
		Select("COALESCE(SUM(remaining_quota), 0)").Scan(&unpaid).Error
	return unpaid, err
}

func refreshCustomerBillPayments(userID int) (pending int64, review bool, err error) {
	err = DB.Transaction(func(tx *gorm.DB) error {
		userQuery, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(userQuery).Select("id", "credit_limit", "credit_used", "customer_billing_started_at").Take(&user).Error; err != nil {
			return err
		}
		if err := startCustomerBillingOnCredit(tx, &user, common.GetTimestamp()); err != nil {
			return err
		}
		pending, err = reconcileCustomerBillPayments(tx, user)
		return err
	})
	if errors.Is(err, ErrCustomerBillBalance) {
		return pending, true, nil
	}
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, false, nil
	}
	return pending, false, err
}

func allocateCustomerBillPayment(tx *gorm.DB, entry FundEntry) error {
	amount := -entry.QuotaDelta
	for amount > 0 {
		var events []CustomerBillEvent
		// For unmatched legacy receipts the event's ID at intake is unknown.
		// Leave ambiguous same-second events for reconciliation.
		query := tx.Select("id", "remaining_quota").Where("user_id = ? AND remaining_quota > 0 AND occurred_at < ?", entry.UserId, entry.CreatedAt).
			Order("period_at ASC, occurred_at ASC, id ASC").Limit(customerBillAllocationBatchSize)
		if err := lockForUpdate(query).Find(&events).Error; err != nil {
			return err
		}
		if len(events) == 0 {
			return ErrCustomerBillBalance
		}
		var batch customerBillAllocationBatch
		amount = batch.allocateQuota(events, amount, nil)
		if err := batch.persist(tx, entry.Id); err != nil {
			return err
		}
	}
	return nil
}
