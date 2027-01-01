package model

import (
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

var (
	ErrInvalidCreditLimit         = errors.New("invalid credit limit")
	ErrCreditLimitBelowUsed       = errors.New("credit limit must cover outstanding credit and wallet overdraft")
	ErrWalletSettlementRolledBack = errors.New("wallet settlement rolled back")
	ErrWalletCommitUncertain      = errors.New("wallet commit could not be confirmed")
	ErrLegacyQuotaInsufficient    = errors.New("insufficient wallet balance and available credit")
)

func (u *User) AvailableWalletQuota() int {
	return u.Quota + max(0, u.CreditLimit-u.CreditUsed)
}

func (u *User) availableCreditQuota() int {
	return max(0, u.CreditLimit-u.CreditUsed+min(0, u.Quota))
}

func GetUserCreditBalance(userID int) (User, error) {
	var user User
	err := DB.Select("id", "quota", "used_quota", "credit_limit", "credit_used", "credit_settled").
		First(&user, "id = ?", userID).Error
	return user, err
}

func GetUserBillingBalance(userID int) (available, used int, err error) {
	u, err := GetUserCreditBalance(userID)
	return u.AvailableWalletQuota(), u.UsedQuota, err
}

func SetUserCreditLimit(id, limit int) error {
	if limit < 0 || limit > common.MaxWalletQuota || id <= 0 {
		return ErrInvalidCreditLimit
	}
	return DB.Transaction(func(tx *gorm.DB) error {
		user, err := creditUserForUpdate(tx, id)
		if err != nil {
			return err
		}
		var row User
		if err := lockForUpdate(user).Select("id", "quota", "credit_limit", "credit_used", "customer_billing_started_at").Take(&row).Error; err != nil {
			return err
		}
		if limit < row.CreditUsed || limit-row.CreditUsed < max(0, -row.Quota) {
			return ErrCreditLimitBelowUsed
		}
		if row.CreditLimit != limit {
			if err := user.Update("credit_limit", limit).Error; err != nil {
				return err
			}
			row.CreditLimit = limit
		}
		return startCustomerBillingOnCredit(tx, &row, common.GetTimestamp())
	})
}

// SettleWalletQuota applies the difference from the SQL precharge and
// converts overdraft to credit within the account's remaining limit.
func SettleWalletQuota(id, prepaid, actual int, usage ...CustomerBillUsage) (credit int, err error) {
	return SettleWalletWithToken(id, prepaid, actual, nil, usage...)
}
func SettleWalletWithToken(id, prepaid, actual int, token *SettlementToken, usage ...CustomerBillUsage) (credit int, err error) {
	return settleWallet(id, prepaid, actual, token, nil, usage...)
}

// WalletSettlement reports money actually moved, separately from delivered usage.
type WalletSettlement struct {
	Credit      int
	Uncollected int
}

// SettleDeliveredWallet caps an already delivered response under the account lock.
// The caller must record the shortfall separately from the customer debit.
func SettleDeliveredWallet(id, prepaid, actual int, token *SettlementToken, usage ...CustomerBillUsage) (WalletSettlement, error) {
	var result WalletSettlement
	_, err := settleWallet(id, prepaid, actual, token, &result, usage...)
	if err != nil {
		return WalletSettlement{}, err
	}
	return result, nil
}

func settleWallet(id, prepaid, actual int, token *SettlementToken, delivered *WalletSettlement, usage ...CustomerBillUsage) (credit int, err error) {
	if prepaid == 0 && actual == 0 {
		if len(usage) == 0 {
			return 0, nil
		}
		// A free request only needs a write transaction if it will be included in a bill.
		var user User
		if err := DB.Select("customer_billing_started_at", "credit_limit").Where("id = ?", id).Limit(1).Find(&user).Error; err != nil {
			return 0, err
		}
		if user.CustomerBillingStartedAt == 0 && user.CreditLimit <= 0 {
			return 0, nil
		}
	}
	result := delivered
	if result == nil {
		result = &WalletSettlement{}
	}
	err = settlePaired(int64(actual-prepaid), token, id, func(tx *gorm.DB) error {
		var writeErr error
		*result = WalletSettlement{}
		result.Credit, writeErr = applyWalletCharge(tx, id, prepaid, actual, false, delivered, usage...)
		return writeErr
	}, result)
	credit = result.Credit
	if err != nil {
		if errors.Is(err, ErrSettlementCommitUnknown) {
			return 0, fmt.Errorf("%w: %w", ErrWalletCommitUncertain, err)
		}
		return 0, fmt.Errorf("%w: %w", ErrWalletSettlementRolledBack, err)
	}
	if prepaid-actual+result.Uncollected+credit != 0 {
		rearmWalletQuotaReminderIfRecovered(id)
	}
	return credit, nil
}

func walletTransaction(db *gorm.DB, apply func(*gorm.DB) error) error {
	var committing bool
	err := db.Transaction(func(tx *gorm.DB) error {
		err := apply(tx)
		committing = err == nil
		return err
	})
	if err == nil {
		return nil
	}
	if committing {
		return fmt.Errorf("%w: %w", ErrWalletCommitUncertain, err)
	}
	return fmt.Errorf("%w: %w", ErrWalletSettlementRolledBack, err)
}

// settleWalletQuotaTx rejects charges beyond the credit ceiling in
// the same transaction as the final wallet debit or refund.
func settleWalletQuotaTx(tx *gorm.DB, id, prepaid, actual int, requireAvailable bool, usage ...CustomerBillUsage) (int, error) {
	return applyWalletCharge(tx, id, prepaid, actual, requireAvailable, nil, usage...)
}

func applyWalletCharge(tx *gorm.DB, id, prepaid, actual int, requireAvailable bool, delivered *WalletSettlement, usage ...CustomerBillUsage) (int, error) {
	if prepaid < 0 || actual < 0 {
		return 0, errors.New("invalid wallet settlement amount")
	}
	user, err := creditUserForUpdate(tx, id)
	if err != nil {
		return 0, err
	}
	var row User
	if err := lockForUpdate(user).Select("id", "quota", "credit_limit", "credit_used", "wallet_reserved_quota", "customer_billing_started_at").Take(&row).Error; err != nil {
		return 0, err
	}
	delta := actual - prepaid
	// Quota already excludes every in-flight reservation. Only this request's
	// own hold may be spent alongside the remaining unreserved capacity.
	if requireAvailable && row.AvailableWalletQuota() < delta {
		return 0, ErrLegacyQuotaInsufficient
	}
	if row.CreditLimit > 0 || row.CustomerBillingStartedAt > 0 {
		available := max(0, row.AvailableWalletQuota()+prepaid)
		if actual > available {
			if delivered == nil {
				return 0, ErrLegacyQuotaInsufficient
			}
			delivered.Uncollected = actual - available
			actual = available
			delta = actual - prepaid
		}
	}

	quota := row.Quota - delta
	// Reservations affect admission. Assign the settled charge using the cash
	// balance before those holds, including precharges made before the counter existed.
	committedWallet := int64(row.Quota) + max(row.WalletReservedQuota, int64(prepaid))
	unfunded := max(0, int64(actual)-max(0, committedWallet))
	existingWalletDebt := max(0, -committedWallet)
	remainingCredit := max(0, int64(row.CreditLimit)-int64(row.CreditUsed)-existingWalletDebt)
	credit := int(min(unfunded, remainingCredit))
	if quota+credit > common.MaxWalletQuota || quota+credit < -common.MaxWalletQuota {
		return 0, ErrWalletQuotaLimitExceeded
	}
	if (row.CustomerBillingStartedAt > 0 || row.CreditLimit > 0) && (actual > 0 || len(usage) > 0) {
		if err := startCustomerBillingOnCredit(tx, &row, common.GetTimestamp()); err != nil {
			return 0, err
		}
		var fact CustomerBillUsage
		if len(usage) > 0 {
			fact = usage[0]
		}
		walletDebt := unfunded - int64(credit)
		if err := recordCustomerBillCharge(tx, id, actual, credit, walletDebt, fact); err != nil {
			return 0, err
		}
	}
	reserved := max(0, row.WalletReservedQuota-int64(prepaid))
	if delta == 0 && credit == 0 && reserved == row.WalletReservedQuota {
		return 0, nil
	}
	err = user.Updates(map[string]any{
		"quota":                 gorm.Expr("quota + ?", credit-delta),
		"credit_used":           gorm.Expr("credit_used + ?", credit),
		"wallet_reserved_quota": reserved,
	}).Error
	return credit, err
}

func ChargeLegacyWallet(id, amount int) (int, error) {
	return chargeLegacyWallet(id, amount, true)
}

func ChargeLegacyWalletForced(id, amount int) (int, error) {
	return chargeLegacyWallet(id, amount, false)
}

func ChargeLegacyWalletWithUsage(id, amount int, usage CustomerBillUsage) (int, error) {
	return chargeLegacyWallet(id, amount, false, usage)
}

func GetLegacyWalletAvailableQuota(id int) (int64, error) {
	available, _, err := GetUserBillingBalance(id)
	return int64(available), err
}

func chargeLegacyWallet(id, amount int, requireAvailable bool, usage ...CustomerBillUsage) (int, error) {
	if amount <= 0 {
		return 0, nil
	}
	var credit int
	err := walletTransaction(DB, func(tx *gorm.DB) error {
		var err error
		credit, err = settleWalletQuotaTx(tx, id, 0, amount, requireAvailable, usage...)
		return err
	})
	if err != nil {
		return 0, err
	}
	syncWalletQuotaCache(id, credit-amount, "wallet charge")
	return credit, nil
}

func creditUserForUpdate(tx *gorm.DB, id int) (*gorm.DB, error) {
	user := tx.Model(&User{}).Where("id = ?", id).Session(&gorm.Session{})
	// SQLite 不支持 FOR UPDATE，先用空操作 UPDATE 取得写锁，避免读后升级锁失败。
	if common.UsingMainDatabase(common.DatabaseTypeSQLite) {
		if err := user.UpdateColumn("credit_used", gorm.Expr("credit_used")).Error; err != nil {
			return nil, err
		}
	}
	return user, nil
}

// Refunds cancel debt. Unlike repayments, they never increase credit_settled.
func reduceUserCreditUsedTx(tx *gorm.DB, id int, amount int64) (int64, error) {
	if amount <= 0 {
		return 0, nil
	}
	user, err := creditUserForUpdate(tx, id)
	if err != nil {
		return 0, err
	}
	var row struct{ CreditUsed int64 }
	if err := lockForUpdate(user).
		Select("credit_used").Scan(&row).Error; err != nil {
		return 0, err
	}
	reduced := min(amount, max(row.CreditUsed, 0))
	if reduced == 0 {
		return 0, nil
	}
	return reduced, user.Update("credit_used", gorm.Expr("credit_used - ?", reduced)).Error
}

// RefundWalletCredit restores the paid portion to cash when a top-up has
// already cleared some or all of the charge's outstanding debt.
func RefundWalletCredit(id, refund, creditConsumed int) (int, error) {
	return refundWalletCredit(id, refund, creditConsumed)
}

func RefundWalletCreditWithUsage(id, refund, creditConsumed int, usage CustomerBillUsage) (int, error) {
	return refundWalletCredit(id, refund, creditConsumed, usage)
}

func refundWalletCredit(id, refund, creditConsumed int, usage ...CustomerBillUsage) (int, error) {
	if refund <= 0 {
		return 0, nil
	}
	if creditConsumed <= 0 && len(usage) == 0 {
		return 0, IncreaseUserQuota(id, refund, true)
	}
	var reduced, walletAdded int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		reduced, walletAdded, err = refundWalletCreditTx(tx, id, refund, creditConsumed, usage...)
		return err
	})
	if err != nil {
		return 0, err
	}
	syncWalletAfterAccountCommit(id, walletAdded, "wallet refund")
	return reduced, nil
}

func refundWalletCreditTx(tx *gorm.DB, id, refund, creditConsumed int, usage ...CustomerBillUsage) (int, int, error) {
	limit := int64(min(refund, max(0, creditConsumed)))
	trackBill := false
	if len(usage) > 0 {
		userQuery, err := creditUserForUpdate(tx, id)
		if err != nil {
			return 0, 0, err
		}
		var user User
		if err := lockForUpdate(userQuery).Select("id", "credit_used", "customer_billing_started_at").Take(&user).Error; err != nil {
			return 0, 0, err
		}
		trackBill = user.CustomerBillingStartedAt > 0
		if trackBill {
			if limit > 0 {
				if err := reconcileCustomerCreditAttribution(tx, user, true); err != nil {
					return 0, 0, err
				}
			}
			limit, err = recordCustomerBillRefund(tx, id, refund, creditConsumed, usage[0])
			if err != nil {
				return 0, 0, err
			}
		}
	}
	reduced, err := reduceUserCreditUsedTx(tx, id, limit)
	if err != nil {
		return 0, 0, err
	}
	if trackBill && reduced != limit {
		return 0, 0, ErrCustomerBillBalance
	}
	cash := int64(refund) - reduced
	if cash < 0 || cash > common.MaxWalletQuota {
		return 0, 0, ErrWalletQuotaLimitExceeded
	}
	if cash > 0 {
		r := tx.Model(&User{}).Where("id = ? AND quota <= ?", id, common.MaxWalletQuota-cash).Update("quota", gorm.Expr("quota + ?", cash))
		if r.Error != nil {
			return 0, 0, r.Error
		}
		if r.RowsAffected != 1 {
			return 0, 0, ErrWalletQuotaLimitExceeded
		}
	}
	return int(reduced), int(cash), nil
}
