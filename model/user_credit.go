package model

import (
	"context"
	"errors"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/go-redis/redis/v8"
	"gorm.io/gorm"
)

var (
	ErrInvalidCreditLimit         = errors.New("invalid credit limit")
	ErrCreditLimitBelowUsed       = errors.New("credit limit must cover outstanding credit and wallet overdraft")
	ErrCreditSettlementRolledBack = errors.New("credit wallet settlement rolled back")
	ErrCreditCommitUncertain      = errors.New("credit wallet commit could not be confirmed")
	ErrLegacyQuotaInsufficient    = errors.New("insufficient wallet balance and available credit")
)

func (u *User) AvailableWalletQuota() int {
	return u.Quota + max(0, u.CreditLimit-u.CreditUsed) - u.WalletReserved
}

func GetUserCreditBalance(userID int) (User, error) {
	var u User
	err := DB.Select("id", "quota", "used_quota", "credit_limit", "credit_used", "credit_settled", "wallet_reserved").First(&u, "id = ?", userID).Error
	if err == nil && u.CreditLimit == 0 && common.RedisEnabled {
		u.Quota, err = GetUserQuota(userID, false)
	}
	return u, err
}

// Credit accounts settle in SQL. Ordinary wallets can have newer prepaid
// reservations in the existing Redis quota cache.
func GetUserBillingBalance(userID int) (available, used int, err error) {
	u, err := GetUserCreditBalance(userID)
	return u.AvailableWalletQuota(), u.UsedQuota, err
}

func SetUserCreditLimit(id, limit int) error {
	if limit < 0 || limit > common.MaxWalletQuota || id <= 0 {
		return ErrInvalidCreditLimit
	}
	// Finish prepaid deltas already queued by this instance before switching
	// the account to the fork's synchronous credit-wallet path.
	if common.BatchUpdateEnabled && limit > 0 && !hasCreditLine(id) {
		batchUpdate()
	}
	var closing bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		user, err := creditUserForUpdate(tx, id)
		if err != nil {
			return err
		}
		var row User
		if err = lockForUpdate(user).Select("quota", "credit_limit", "credit_used", "wallet_reserved").Take(&row).Error; err != nil {
			return err
		}
		if limit < row.CreditUsed || limit-row.CreditUsed < max(0, row.WalletReserved-row.Quota) {
			return ErrCreditLimitBelowUsed
		}
		if row.CreditLimit == limit {
			return nil
		}
		if row.CreditLimit == 0 && limit > 0 && common.BatchUpdateEnabled && common.RedisEnabled {
			// Another gateway may still have a prepaid debit in its batch. A hot
			// prepaid balance in Redis must agree with SQL before we lend against it.
			cash, err := common.RDB.HGet(context.Background(), getUserCacheKey(id), "Quota").Int64()
			if err != nil && !errors.Is(err, redis.Nil) {
				return err
			}
			if err == nil && cash != int64(row.Quota) {
				return common.NewMessage("Wallet updates are pending. Retry after they have been posted")
			}
		}
		if limit == 0 && row.WalletReserved > 0 {
			return common.NewMessage("Wallet updates are pending. Retry after they have been posted")
		}
		closing = limit == 0
		return user.Update("credit_limit", limit).Error
	})
	if err == nil && closing {
		// Prepaid readers will use Redis again after the credit line closes.
		if cacheErr := invalidateUserCache(id); cacheErr != nil {
			common.SysError(cacheErr.Error())
		}
	}
	return err
}

// As in the fork, wallet mutations bypass batching on an active credit line.
// Read the limit from SQL: develop's user-auth cache does not store credit.
func hasCreditLine(id int) bool {
	var limit int
	err := DB.Model(&User{}).Where("id = ?", id).Select("credit_limit").Scan(&limit).Error
	return err != nil || limit > 0
}

// ReserveCreditWallet only commits a hold. The cash balance and receivable
// change when the request is settled. Delivered usage may reserve a deficit.
func ReserveCreditWallet(id, amount int, requireAvailable bool) (bool, error) {
	if amount <= 0 {
		return true, nil
	}
	user := DB.Model(&User{}).Where("id = ? AND credit_limit > 0", id)
	if requireAvailable {
		user = user.Where("quota + credit_limit - credit_used - wallet_reserved >= ?", amount)
	}
	result := user.UpdateColumn("wallet_reserved", gorm.Expr("wallet_reserved + ?", amount))
	return result.RowsAffected == 1, result.Error
}

func SettleCreditWallet(id, reserved, actual int) (credit int, err error) {
	if reserved == 0 && actual == 0 {
		return 0, nil
	}
	err = creditWalletTransaction(DB, func(tx *gorm.DB) error {
		var err error
		credit, err = settleCreditWalletTx(tx, id, reserved, actual, false)
		return err
	})
	if err != nil {
		return 0, err
	}
	if actual > credit {
		if err := invalidateUserCache(id); err != nil {
			common.SysError(err.Error())
		}
	}
	return credit, nil
}

func creditWalletTransaction(db *gorm.DB, apply func(*gorm.DB) error) error {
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
		return fmt.Errorf("%w: %w", ErrCreditCommitUncertain, err)
	}
	return fmt.Errorf("%w: %w", ErrCreditSettlementRolledBack, err)
}

func settleCreditWalletTx(tx *gorm.DB, id, reserved, actual int, requireAvailable bool) (int, error) {
	user, err := creditUserForUpdate(tx, id)
	if err != nil {
		return 0, err
	}
	var row User
	if err := lockForUpdate(user).Select("quota", "credit_limit", "credit_used", "wallet_reserved").Take(&row).Error; err != nil {
		return 0, err
	}
	if reserved < 0 || reserved > row.WalletReserved || actual < 0 {
		return 0, errors.New("invalid credit wallet settlement amount")
	}
	if requireAvailable && row.AvailableWalletQuota() < actual {
		return 0, ErrLegacyQuotaInsufficient
	}

	cash := min(actual, max(0, row.Quota))
	remaining := max(0, row.CreditLimit-row.CreditUsed-max(0, -row.Quota))
	credit := min(actual-cash, remaining)
	err = user.Updates(map[string]any{
		"wallet_reserved": gorm.Expr("wallet_reserved - ?", reserved),
		"quota":           gorm.Expr("quota - ?", actual-credit),
		"credit_used":     gorm.Expr("credit_used + ?", credit),
	}).Error
	return credit, err
}

// ChargeLegacyWallet records only the overdraft created by this charge.
func ChargeLegacyWallet(id, amount int) (int, error) {
	return chargeLegacyWallet(id, amount, false)
}

func ChargeLegacyWalletForced(id, amount int) (int, error) {
	return chargeLegacyWallet(id, amount, true)
}

func GetLegacyWalletAvailableQuota(id int) (int64, error) {
	available, _, err := GetUserBillingBalance(id)
	return int64(available), err
}

func chargeLegacyWallet(id, amount int, force bool) (int, error) {
	if amount <= 0 {
		return 0, nil
	}
	if !hasCreditLine(id) {
		return 0, DecreaseUserQuota(id, amount, false)
	}
	var credit int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		credit, err = chargeLegacyWalletTx(tx, id, amount, force)
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := invalidateUserCache(id); err != nil {
		common.SysError(err.Error())
	}
	return credit, nil
}

func chargeLegacyWalletTx(tx *gorm.DB, id, amount int, force bool) (int, error) {
	if amount <= 0 {
		return 0, nil
	}
	return settleCreditWalletTx(tx, id, 0, amount, !force)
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
	if refund <= 0 {
		return 0, nil
	}
	if creditConsumed <= 0 {
		return 0, IncreaseUserQuota(id, refund, true)
	}
	var reduced int
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		reduced, err = refundWalletCreditTx(tx, id, refund, creditConsumed)
		return err
	})
	if err != nil {
		return 0, err
	}
	if err := invalidateUserCache(id); err != nil {
		common.SysError(err.Error())
	}
	return reduced, nil
}

func refundWalletCreditTx(tx *gorm.DB, id, refund, creditConsumed int) (int, error) {
	reduced, err := reduceUserCreditUsedTx(tx, id, int64(min(refund, max(0, creditConsumed))))
	if err != nil {
		return 0, err
	}
	cash := refund - int(reduced)
	if cash > 0 {
		r := tx.Model(&User{}).Where("id = ? AND quota <= ?", id, common.MaxWalletQuota-cash).Update("quota", gorm.Expr("quota + ?", cash))
		if r.Error != nil {
			return 0, r.Error
		}
		if r.RowsAffected != 1 {
			return 0, ErrWalletQuotaLimitExceeded
		}
	}
	return int(reduced), nil
}
