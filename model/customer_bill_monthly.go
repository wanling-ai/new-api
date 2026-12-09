package model

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func CustomerBillMonthStart(at time.Time) time.Time {
	year, month, _ := at.In(customerBillTimezone).Date()
	return time.Date(year, month, 1, 0, 0, 0, 0, customerBillTimezone)
}

// IssueMonthlyCustomerBills can be retried after a partial run. Each bill and
// its events are committed together under the same account lock as repayments.
func IssueMonthlyCustomerBills(ctx context.Context, now time.Time) (int, error) {
	var users []User
	issued := 0
	var failed error
	result := DB.WithContext(ctx).Select("id").
		Where("customer_billing_started_at > 0 OR credit_limit > 0").
		FindInBatches(&users, 200, func(_ *gorm.DB, _ int) error {
			for _, user := range users {
				for {
					if err := ctx.Err(); err != nil {
						return err
					}
					created, err := issueNextMonthlyCustomerBill(ctx, user.Id, now)
					if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
						failed = errors.Join(failed, fmt.Errorf("customer %d: %w", user.Id, err))
					}
					if !created || err != nil {
						break
					}
					issued++
				}
			}
			return nil
		})
	return issued, errors.Join(failed, result.Error)
}

func issueNextMonthlyCustomerBill(ctx context.Context, userID int, now time.Time) (bool, error) {
	cutoff := CustomerBillMonthStart(now)
	created := false
	err := DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		query, err := creditUserForUpdate(tx, userID)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(query).Select("id", "username", "quota", "credit_limit", "credit_used", "customer_billing_started_at").Take(&user).Error; err != nil {
			return err
		}
		if err := startCustomerBillingOnCredit(tx, &user, now.Unix()); err != nil {
			return err
		}
		if user.CustomerBillingStartedAt == 0 || user.CustomerBillingStartedAt >= cutoff.Unix() {
			return nil
		}
		period, err := nextMonthlyCustomerBillPeriod(tx, user, cutoff)
		if err != nil || period.Start == 0 {
			return err
		}
		if err := reconcileCustomerCreditAttribution(tx, user, true); err != nil {
			return err
		}
		if err := applyPendingCustomerBillCash(tx, user.Id); err != nil {
			return err
		}
		bill, err := collectCustomerBill(tx, user, period)
		if err != nil {
			return err
		}
		bill.MonthlyPeriod = CustomerBillMonthStart(time.Unix(period.Start, 0)).Unix()
		if err := storeCustomerBill(tx, &bill, now); err != nil {
			return err
		}
		created = true
		return nil
	})
	return created && err == nil, err
}

// Find the oldest uncovered usage, including gaps before an imported or
// already-issued statement. An existing statement keeps its original dates.
func nextMonthlyCustomerBillPeriod(tx *gorm.DB, user User, cutoff time.Time) (CustomerBillPeriod, error) {
	enabled := time.Unix(user.CustomerBillingStartedAt, 0).In(customerBillTimezone)
	year, month, day := enabled.Date()
	firstDay := time.Date(year, month, day, 0, 0, 0, 0, customerBillTimezone).Unix()
	eventDate := clause.Column{Table: tx.NamingStrategy.TableName("CustomerBillEvent"), Name: "period_at"}
	bills := tx.Model(&CustomerBill{}).Where("user_id = ?", user.Id)
	covered := bills.Session(&gorm.Session{}).Select("1").
		Where(clause.Lte{Column: clause.Column{Name: "start"}, Value: eventDate}).
		Where(clause.Gt{Column: clause.Column{Name: "end"}, Value: eventDate})
	var earliest CustomerBillEvent
	err := customerBillEvents(tx, user.Id, CustomerBillPeriod{Start: firstDay, End: cutoff.Unix()}).
		Where("NOT EXISTS (?)", covered).Select("id", "period_at").
		Order("period_at ASC, id ASC").Limit(1).Find(&earliest).Error
	if err != nil || earliest.Id == 0 {
		return CustomerBillPeriod{}, err
	}
	monthStart := CustomerBillMonthStart(time.Unix(earliest.PeriodAt, 0))
	nextMonth := monthStart.AddDate(0, 1, 0)
	start, end := max(monthStart.Unix(), firstDay), nextMonth.Unix()
	// A statement created before automatic billing can cover part of this month.
	var prior, following CustomerBill
	if err := bills.Session(&gorm.Session{}).Select("end").
		Where(clause.Gt{Column: clause.Column{Name: "end"}, Value: start}).
		Where(clause.Lte{Column: clause.Column{Name: "end"}, Value: earliest.PeriodAt}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "end"}, Desc: true}).
		Limit(1).Find(&prior).Error; err != nil {
		return CustomerBillPeriod{}, err
	}
	if err := bills.Session(&gorm.Session{}).Select("start").
		Where(clause.Gt{Column: clause.Column{Name: "start"}, Value: earliest.PeriodAt}).
		Where(clause.Lt{Column: clause.Column{Name: "start"}, Value: end}).
		Order(clause.OrderByColumn{Column: clause.Column{Name: "start"}}).
		Limit(1).Find(&following).Error; err != nil {
		return CustomerBillPeriod{}, err
	}
	if following.Start > 0 {
		end = following.Start
	}
	return CustomerBillPeriod{
		Start: max(start, prior.End),
		End:   end,
		Due:   nextMonth.AddDate(0, 0, 15).Unix(), // The 16th at midnight, exclusive.
	}, nil
}
