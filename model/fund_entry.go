package model

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// FundEntry and ApplyCashInflowTx are ported from reputationly/new-api
// (2ecab3a74, cb4ae28a6, 2f994da16). QuotaDelta is in gateway quota units.
// CashFen records the CNY amount in fen when the order supplies it.
type FundEntry struct {
	Id         int    `json:"id"`
	UserId     int    `json:"user_id" gorm:"index"`
	CreatedAt  int64  `json:"created_at" gorm:"bigint;index"`
	Account    string `json:"account" gorm:"type:varchar(16);index"`
	Kind       string `json:"kind" gorm:"type:varchar(24);index"`
	QuotaDelta int64  `json:"quota_delta" gorm:"bigint"`
	CashFen    int64  `json:"cash_fen" gorm:"bigint"`
	Source     string `json:"source" gorm:"type:varchar(32);index"`
	RefType    string `json:"ref_type" gorm:"type:varchar(24);not null;uniqueIndex:idx_fund_entry_ref,priority:1"`
	RefId      string `json:"ref_id" gorm:"type:varchar(64);not null;uniqueIndex:idx_fund_entry_ref,priority:2"`
	OperatorId int    `json:"operator_id" gorm:"index"`
	Remark     string `json:"remark" gorm:"type:varchar(255)"`
}

const (
	FundAccountCash     = "cash"
	FundAccountCredit   = "credit"
	FundKindPrepay      = "prepay"
	FundKindARSettle    = "ar_settle"
	FundSourceOnlinePay = "online_pay"
	FundSourceAdminCash = "admin_cash"
	FundRefTopUp        = "topup"
	FundRefAdminOp      = "admin_op"
)

var ErrPaymentReferenceRecorded = errors.New("payment reference already recorded")

// RecordAdminCashPrepay ports the fork's administrator prepay operation.
// The payment reference identifies one receipt across all customer accounts.
func RecordAdminCashPrepay(entry FundEntry, operatorRole int) (int64, error) {
	digest := sha256.Sum256([]byte(strings.ToUpper(entry.RefId)))
	entry.RefId = fmt.Sprintf("%x", digest[:30])
	entry.RefType = FundRefAdminOp
	entry.Source = FundSourceAdminCash

	var repaid int64
	err := DB.Transaction(func(tx *gorm.DB) error {
		var err error
		repaid, err = applyCashInflowTx(tx, entry, nil, &operatorRole)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrUserQuotaPermission) {
			return 0, err
		}
		// The unique index is the final guard when operators submit the same
		// receipt concurrently, including for different customer accounts.
		var existing FundEntry
		if DB.Select("id").Where("ref_type = ? AND ref_id = ?", entry.RefType, entry.RefId).Take(&existing).Error == nil {
			return 0, ErrPaymentReferenceRecorded
		}
		return 0, err
	}
	syncCreditUserQuotaCache(entry.UserId, int(entry.QuotaDelta-repaid), "offline payment")
	return repaid, nil
}

// TopUp.TradeNo can hold 255 characters. The upstream ledger key allows 64,
// including the suffix of a repayment entry.
func fundEntryRef(ref, suffix string) string {
	if utf8.RuneCountInString(ref) > 64-len(suffix) {
		digest := sha256.Sum256([]byte(ref))
		ref = fmt.Sprintf("%x", digest[:30])
	}
	return ref + suffix
}

// ApplyCashInflowTx repays outstanding credit, then adds any remainder to the
// wallet. The caller locks the pending order and commits its status, both fund
// entries and the user balances in the same transaction.
func ApplyCashInflowTx(tx *gorm.DB, entry FundEntry, userUpdates map[string]any) (int64, error) {
	return applyCashInflowTx(tx, entry, userUpdates, nil)
}

func applyCashInflowTx(tx *gorm.DB, entry FundEntry, userUpdates map[string]any, operatorRole *int) (int64, error) {
	if entry.QuotaDelta <= 0 || entry.QuotaDelta > common.MaxWalletQuota || entry.CashFen < 0 {
		return 0, ErrInvalidTopUpQuota
	}
	if entry.RefType == "" || entry.RefId == "" {
		return 0, errors.New("missing cash inflow reference")
	}
	lockedUser, err := creditUserForUpdate(tx, entry.UserId)
	if err != nil {
		return 0, err
	}
	var user User
	if err := lockForUpdate(lockedUser).Select("quota", "credit_used", "credit_settled", "role").Take(&user).Error; err != nil {
		return 0, err
	}
	if operatorRole != nil && *operatorRole != common.RoleRootUser && *operatorRole <= user.Role {
		return 0, ErrUserQuotaPermission
	}
	settled := min(entry.QuotaDelta, int64(max(user.CreditUsed, 0)))
	settledFen := decimal.NewFromInt(entry.CashFen).Mul(decimal.NewFromInt(settled)).
		DivRound(decimal.NewFromInt(entry.QuotaDelta), 0).IntPart()
	prepay := entry
	prepay.Account, prepay.Kind = FundAccountCash, FundKindPrepay
	prepay.RefId = fundEntryRef(entry.RefId, "")
	prepay.QuotaDelta -= settled
	prepay.CashFen -= settledFen
	if int64(user.Quota) > common.MaxWalletQuota-prepay.QuotaDelta || int64(user.CreditSettled) > math.MaxInt64-settled {
		return 0, ErrTopUpQuotaLimitExceeded
	}
	// A completed order returns before entering this function. A conflicting
	// ledger entry on a still-pending order must roll back the order, on every
	// dialect (MySQL's affected-row counts vary with clientFoundRows).
	if err := tx.Create(&prepay).Error; err != nil {
		return 0, err
	}
	if settled > 0 {
		entry.Account, entry.Kind = FundAccountCredit, FundKindARSettle
		entry.QuotaDelta, entry.CashFen = -settled, settledFen
		entry.RefId = fundEntryRef(entry.RefId, ":ar")
		if err := tx.Create(&entry).Error; err != nil {
			return 0, err
		}
	}

	updates := make(map[string]any, len(userUpdates)+3)
	maps.Copy(updates, userUpdates)
	updates["quota"] = gorm.Expr("quota + ?", prepay.QuotaDelta)
	updates["credit_used"] = gorm.Expr("credit_used - ?", settled)
	updates["credit_settled"] = gorm.Expr("credit_settled + ?", settled)
	update := tx.Model(&User{}).Where("id = ? AND quota <= ?", entry.UserId, common.MaxWalletQuota-prepay.QuotaDelta)
	if settled > 0 {
		update = update.Where("credit_used >= ?", settled)
	}
	res := update.Updates(updates)
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected != 1 {
		return 0, errors.New("cash inflow balance changed")
	}
	return settled, nil
}
