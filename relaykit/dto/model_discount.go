package dto

import (
	"errors"
	"strings"
)

// ModelDiscount selects one final multiplier. A missing ratio inherits the
// parent rate. Values index either a named tier or one validated enum fact.
type ModelDiscount struct {
	Ratio     float64            `json:"ratio,omitempty"`
	Dimension string             `json:"dimension,omitempty"`
	Values    map[string]float64 `json:"values,omitempty"`
}

type ModelDiscounts map[string]ModelDiscount

func (rules ModelDiscounts) Validate() error {
	for model, rule := range rules {
		if strings.TrimSpace(model) == "" || !(rule.Ratio >= 0 && rule.Ratio <= 1) {
			return errors.New("Invalid model discount")
		}
		if len(rule.Values) == 0 && (rule.Ratio == 0 || rule.Dimension != "") {
			return errors.New("Invalid model discount")
		}
		if rule.Dimension != strings.TrimSpace(rule.Dimension) {
			return errors.New("Invalid model discount")
		}
		for name, ratio := range rule.Values {
			if strings.TrimSpace(name) == "" || !(ratio > 0 && ratio <= 1) {
				return errors.New("Invalid model discount")
			}
		}
	}
	return nil
}
