package journeyplanner

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
)

func fareRiderCondition(rider ctdf.FareRiderCategory) string {
	label := rider.Name
	if rider.MinimumAge != nil && rider.MaximumAge != nil {
		label += fmt.Sprintf(" (ages %d–%d)", *rider.MinimumAge, *rider.MaximumAge)
	} else if rider.MinimumAge != nil {
		label += fmt.Sprintf(" (age %d+)", *rider.MinimumAge)
	} else if rider.MaximumAge != nil {
		label += fmt.Sprintf(" (up to age %d)", *rider.MaximumAge)
	}
	if rider.ProofRequired != "" {
		label += "; proof required: " + rider.ProofRequired
	}
	return "Passenger eligibility: " + label
}

func selectedFareRailcards(catalogue *fareCatalogue, selected map[string]bool, requested []ctdf.FareCardSelection, travelDate time.Time) []ctdf.FareRiderCategory {
	byStableID := make(map[string]ctdf.FareRiderCategory)
	consider := func(rider ctdf.FareRiderCategory) {
		if !fareRiderIsDiscountCard(rider) || (!travelDate.IsZero() && !fareDateWithinRange(travelDate, rider.EffectiveFrom, rider.EffectiveTo)) {
			return
		}
		stableID := fareCardStableIdentifier(rider)
		key := rider.DatasetID + "\x00" + stableID
		previous, exists := byStableID[key]
		if !exists || rider.EffectiveFrom.After(previous.EffectiveFrom) {
			byStableID[key] = rider
		}
	}
	for ref := range selected {
		if rider, exists := catalogue.riders[ref]; exists {
			consider(rider)
		}
	}
	for _, selection := range requested {
		if selection.DatasetID != catalogue.datasetID {
			continue
		}
		for _, rider := range catalogue.riders {
			if !fareRiderIsDiscountCard(rider) {
				continue
			}
			if fareCardStableIdentifier(rider) == selection.SourceIdentifier {
				consider(rider)
			}
		}
	}
	values := make([]ctdf.FareRiderCategory, 0, len(byStableID))
	for _, rider := range byStableID {
		values = append(values, rider)
	}
	sort.Slice(values, func(i, j int) bool {
		if values[i].Name != values[j].Name {
			return values[i].Name < values[j].Name
		}
		return values[i].PrimaryIdentifier < values[j].PrimaryIdentifier
	})
	return values
}

func fareRiderIsDiscountCard(rider ctdf.FareRiderCategory) bool {
	return strings.EqualFold(rider.UserType, "railcard") || strings.EqualFold(rider.UserType, "discount_card") || rider.CardType != ""
}

func resolveFareRiderRefsForAge(catalogue *fareCatalogue, requested string, age *int) (map[string]bool, string, bool) {
	if age == nil || strings.TrimSpace(requested) != "" {
		return resolveFareRiderRefs(catalogue, requested)
	}
	selected := make(map[string]bool)
	assumptions := make([]string, 0)
	for ref, rider := range catalogue.riders {
		if !rider.IsAgeOnlyCategory() || fareRiderIsDiscountCard(rider) || !fareRiderAgeMatches(rider, *age) {
			continue
		}
		selected[ref] = true
		assumptions = append(assumptions, rider.Name)
	}
	if len(selected) == 0 {
		return selected, fmt.Sprintf("Passenger age: %d.", *age), true
	}
	return selected, fmt.Sprintf("Passenger age: %d; fare category: %s.", *age, strings.Join(uniqueFareNames(assumptions), ", ")), true
}

func fareRiderMatches(catalogue *fareCatalogue, ref string, selected map[string]bool, useRailAdultBaseline bool, cards []ctdf.FareRiderCategory) bool {
	if ref == "" || selected[ref] {
		return true
	}
	category := catalogue.riders[ref]
	if strings.EqualFold(category.UserType, "anyone") && category.MinimumAge == nil && category.MaximumAge == nil && !category.RequiresEligibilityProof() && !fareRiderIsDiscountCard(category) {
		return true
	}
	if !fareRiderIsAdult(ref, catalogue) || category.RequiresEligibilityProof() {
		return false
	}
	// An age-based rail quote derives the passenger's price from the published
	// adult product, even when the active version has no child status rule.
	if useRailAdultBaseline && category.IsDefault && category.IsAgeOnlyCategory() {
		return true
	}
	for _, card := range cards {
		if selected[card.PrimaryIdentifier] {
			return true
		}
	}
	return false
}

func fareRiderAgeMatches(rider ctdf.FareRiderCategory, age int) bool {
	if rider.MinimumAge != nil && age < *rider.MinimumAge {
		return false
	}
	if rider.MaximumAge != nil && age > *rider.MaximumAge {
		return false
	}
	if rider.MinimumAge != nil || rider.MaximumAge != nil {
		return true
	}
	userType := strings.ToLower(strings.TrimSpace(rider.UserType))
	name := strings.ToLower(strings.TrimSpace(rider.Name))
	if userType == "adult" || name == "adult" {
		return age >= 16
	}
	if userType == "child" || name == "child" {
		return age >= 5 && age <= 15
	}
	if userType == "infant" || name == "infant" {
		return age >= 0 && age < 5
	}
	return false
}

func fareRiderIsAdult(ref string, catalogue *fareCatalogue) bool {
	rider, exists := catalogue.riders[ref]
	return exists && (strings.EqualFold(rider.UserType, "adult") || strings.EqualFold(rider.Name, "adult"))
}

func resolveFareRiderRefs(catalogue *fareCatalogue, requested string) (map[string]bool, string, bool) {
	selected := make(map[string]bool)
	requested = strings.TrimSpace(requested)
	assumptions := make([]string, 0)
	if requested != "" {
		for ref, rider := range catalogue.riders {
			if strings.EqualFold(requested, ref) || strings.EqualFold(requested, rider.SourceIdentifier) || strings.EqualFold(requested, rider.Name) {
				selected[ref] = true
				assumptions = append(assumptions, rider.Name)
			}
		}
		if len(selected) == 0 {
			return selected, "", false
		}
		return selected, "Passenger category: " + strings.Join(uniqueFareNames(assumptions), ", ") + " (selected).", true
	}
	for ref, rider := range catalogue.riders {
		if rider.IsDefault && !rider.RequiresEligibilityProof() {
			selected[ref] = true
			assumptions = append(assumptions, rider.Name)
		}
	}
	if len(selected) == 0 {
		return selected, "", true
	}
	assumption := " (default fare category assumed)."
	for ref := range selected {
		rider := catalogue.riders[ref]
		if !strings.EqualFold(rider.UserType, "adult") && !strings.EqualFold(rider.Name, "adult") {
			return selected, "Passenger category: " + strings.Join(uniqueFareNames(assumptions), ", ") + assumption, true
		}
	}
	if len(selected) > 0 {
		assumption = " (adult fare assumed)."
	}
	return selected, "Passenger category: " + strings.Join(uniqueFareNames(assumptions), ", ") + assumption, true
}

func resolveFareMediaRefs(catalogue *fareCatalogue, requested string) (map[string]bool, bool) {
	selected := make(map[string]bool)
	requested = strings.TrimSpace(requested)
	if requested == "" {
		return selected, true
	}
	for ref, media := range catalogue.media {
		if strings.EqualFold(requested, ref) || strings.EqualFold(requested, media.SourceIdentifier) || strings.EqualFold(requested, media.Name) || strings.EqualFold(requested, string(media.Type)) {
			selected[ref] = true
		}
	}
	return selected, len(selected) > 0
}

func uniqueFareNames(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	sort.Strings(result)
	return result
}
