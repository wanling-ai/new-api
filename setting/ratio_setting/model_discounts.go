package ratio_setting

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/types"
)

var groupModelRatios = types.NewRWMap[string, map[string]dto.ModelDiscounts]()

type customerModelRatios = map[string]map[string]dto.ModelDiscounts

func parseGroupModelRatios(raw string, rates map[string]map[string]float64) (customerModelRatios, error) {
	var groups customerModelRatios
	if err := common.UnmarshalJsonStr(raw, &groups); err != nil || groups == nil {
		return nil, common.NewMessage("Invalid model discount")
	}
	for customer, targets := range groups {
		if strings.TrimSpace(customer) == "" || targets == nil {
			return nil, common.NewMessage("Invalid model discount")
		}
		for group, rules := range targets {
			// Reject orphaned discounts that would reactivate on a later group edit.
			if _, ok := rates[customer][group]; rates != nil && !ok {
				return nil, common.NewMessage("Invalid model discount")
			}
			if strings.TrimSpace(group) == "" || rules == nil || rules.Validate() != nil {
				return nil, common.NewMessage("Invalid model discount")
			}
		}
	}
	return groups, nil
}

func UpdateGroupModelRatios(raw string) error {
	groups, err := parseGroupModelRatios(raw, nil)
	if err == nil {
		groupModelRatios.ReplaceAll(groups)
	}
	return err
}

func GroupModelRatiosJSON() string { return groupModelRatios.MarshalJSONString() }

// Read the rate and its optional overrides together, including during a settings reload.
func GetGroupPricing(customer, group string) (float64, dto.ModelDiscounts, bool) {
	common.OptionMapRWMutex.RLock()
	defer common.OptionMapRWMutex.RUnlock()
	rate, ok := GetGroupGroupRatio(customer, group)
	if !ok {
		return rate, nil, false
	}
	targets, _ := groupModelRatios.Get(customer)
	return rate, targets[group], true
}

// Parse before writing. The committed rates and their overrides must be
// published under the same lock used by GetGroupPricing.
func PrepareGroupPricing(values map[string]string) (func(), error) {
	parent, hasParent := values["GroupGroupRatio"]
	child, hasChild := values["GroupModelRatios"]
	if !hasParent && !hasChild {
		return nil, nil
	}
	var rates map[string]map[string]float64
	if hasParent {
		// Decoding null into float64 would silently make the group free.
		var input map[string]map[string]*float64
		if err := common.UnmarshalJsonStr(parent, &input); err != nil || input == nil {
			return nil, common.NewMessage("Invalid parameters")
		}
		rates = make(map[string]map[string]float64, len(input))
		for customer, targets := range input {
			if targets == nil {
				return nil, common.NewMessage("Invalid parameters")
			}
			rates[customer] = make(map[string]float64, len(targets))
			for group, rate := range targets {
				if rate == nil || *rate < 0 {
					return nil, common.NewMessage("Invalid parameters")
				}
				rates[customer][group] = *rate
			}
		}
	}
	var models customerModelRatios
	if hasChild {
		if !hasParent {
			rates = groupGroupRatioMap.ReadAll()
		}
		var err error
		models, err = parseGroupModelRatios(child, rates)
		if err != nil {
			return nil, err
		}
	}
	return func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if hasParent {
			groupGroupRatioMap.ReplaceAll(rates)
			common.OptionMap["GroupGroupRatio"] = parent
		}
		if hasChild {
			groupModelRatios.ReplaceAll(models)
			common.OptionMap["GroupModelRatios"] = child
		}
	}, nil
}
