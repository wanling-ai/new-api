package billingexpr

import (
	"cmp"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
)

// BindDiscount copies just the requested public model and freezes its fallback.
// Published value maps are immutable, including across settings reloads.
func BindDiscount(rules dto.ModelDiscounts, model string, fallback float64) *dto.ModelDiscount {
	d, ok := rules[model]
	if !ok {
		return nil
	}
	d.Ratio = cmp.Or(d.Ratio, fallback)
	return &d
}

func ResolveDiscount(d *dto.ModelDiscount, tier string, facts map[string]any) float64 {
	key := tier
	if d.Dimension != "" {
		key, _ = facts[d.Dimension].(string)
	}
	return cmp.Or(d.Values[key], d.Ratio)
}

// ActiveDiscount retains the fallback when an edited price no longer
// references the saved dimension. Never mutate shared settings or old tasks.
func ActiveDiscount(rule *dto.ModelDiscount, expr string) *dto.ModelDiscount {
	if rule != nil && rule.Dimension != "" && !UsedUsageKeys(expr)[rule.Dimension] {
		return &dto.ModelDiscount{Ratio: rule.Ratio}
	}
	return rule
}

// GroupRatioFor uses the same tier selection for the charge and its log.
func (snap *BillingSnapshot) GroupRatioFor(tier string, facts map[string]any) float64 {
	if snap.ModelDiscount == nil || len(snap.ModelDiscount.Values) == 0 {
		return snap.GroupRatio
	}
	return ResolveDiscount(ActiveDiscount(snap.ModelDiscount, snap.ExprString), tier, facts)
}

// quotaConversion converts raw expression output to quota based on the
// expression version. This is the central dispatch point for future versions
// that may use a different conversion formula.
func quotaConversion(exprOutput float64, snap *BillingSnapshot) float64 {
	if snap.TaskUsageBilling {
		return exprOutput * snap.QuotaPerUnit
	}
	switch snap.ExprVersion {
	default: // v1: coefficients are $/1M tokens prices
		return exprOutput / 1_000_000 * snap.QuotaPerUnit
	}
}

// ComputeTieredQuota runs the Expr from a frozen BillingSnapshot against
// actual token counts and returns the settlement result.
func ComputeTieredQuota(snap *BillingSnapshot, params TokenParams) (TieredResult, error) {
	return ComputeTieredQuotaWithRequest(snap, params, RequestInput{})
}

func ComputeTieredQuotaWithRequest(snap *BillingSnapshot, params TokenParams, request RequestInput) (TieredResult, error) {
	if snap.TaskUsageBilling && UsesFixedPricingByHash(snap.ExprString, snap.ExprHash) {
		return TieredResult{}, fmt.Errorf("fixed pricing is not supported for task usage expressions")
	}
	cost, trace, err := RunExprByHashWithRequest(snap.ExprString, snap.ExprHash, params, request)
	if err != nil {
		return TieredResult{}, err
	}

	quotaBeforeGroup := quotaConversion(cost, snap)
	ratio := snap.GroupRatioFor(trace.MatchedTier, request.Usage)
	afterGroup, clamp := common.QuotaRoundChecked(quotaBeforeGroup * ratio)
	crossed := trace.MatchedTier != snap.EstimatedTier

	result := TieredResult{
		AppliedGroupRatio:      ratio,
		ImageCount:             trace.ImageCount,
		BillingUnit:            trace.BillingUnit,
		FixedPrice:             trace.FixedPrice,
		ActualQuotaBeforeGroup: quotaBeforeGroup,
		ActualQuotaAfterGroup:  afterGroup,
		MatchedTier:            trace.MatchedTier,
		RequestRules:           trace.RequestRules,
		CrossedTier:            crossed,
		Clamp:                  clamp,
	}
	if trace.BillingUnit == BillingUnitToken && UsedVarsByHash(snap.ExprString, snap.ExprHash)["img_cr"] {
		result.BillingTokens = &params
	}
	return result, nil
}
