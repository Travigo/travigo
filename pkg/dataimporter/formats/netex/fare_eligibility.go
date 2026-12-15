package netex

import "strings"

// Filter on NeTEx eligibility and purchase codes, never product display names.
// Unclassified products are common in BODS, so absent metadata isn't a rejection.
func nonPublicFare(node *xmlNode) bool {
	switch node.Name {
	case "UserType":
		switch strings.ToLower(strings.TrimSpace(node.Text)) {
		case "employee", "staff":
			return true
		}
	case "BookingAccess":
		switch strings.ToLower(strings.TrimSpace(node.Text)) {
		case "staff", "authorisedpublic":
			return true
		}
	case "PurchaseWhen":
		switch strings.ToLower(strings.TrimSpace(node.Text)) {
		case "advanceonly", "untilpreviousday":
			return true
		}
	case "TicketType":
		return strings.EqualFold(strings.TrimSpace(node.Text), "promotion")
	}
	return false
}

type fareEligibility struct {
	rejected map[string]bool
}

func collectFareEligibility(frames []*xmlNode) fareEligibility {
	policy := fareEligibility{rejected: map[string]bool{}}
	// Index dependencies before walking references: definitions and references
	// can be in separate files or appear in either order inside a frame.
	dependants := map[string][]string{}
	var pending []string
	var inspect func(*xmlNode, string)
	inspect = func(node *xmlNode, owner string) {
		switch node.Name {
		case "UserProfile", "PurchaseWindow", "BookingArrangements":
			if id := nodeAttr(node, "id"); id != "" {
				if owner != "" && owner != id {
					dependants[id] = append(dependants[id], owner)
				}
				owner = id
			}
		}
		if owner != "" {
			if nonPublicFare(node) && !policy.rejected[owner] {
				policy.rejected[owner] = true
				pending = append(pending, owner)
			}
			if ref := fareEligibilityRef(node); ref != "" {
				dependants[ref] = append(dependants[ref], owner)
			}
		}
		for i := range node.Children {
			inspect(&node.Children[i], owner)
		}
	}
	for _, frame := range frames {
		inspect(frame, "")
	}
	for i := 0; i < len(pending); i++ {
		for _, id := range dependants[pending[i]] {
			if !policy.rejected[id] {
				policy.rejected[id] = true
				pending = append(pending, id)
			}
		}
	}
	return policy
}

func (policy fareEligibility) excludes(node *xmlNode) bool {
	if nonPublicFare(node) {
		return true
	}
	if policy.rejected[fareEligibilityRef(node)] {
		return true
	}
	for i := range node.Children {
		if policy.excludes(&node.Children[i]) {
			return true
		}
	}
	return false
}

func fareEligibilityRef(node *xmlNode) string {
	switch node.Name {
	case "UserProfileRef", "PurchaseWindowRef", "BookingArrangementsRef", "UsageParameterRef":
		return nodeAttr(node, "ref")
	default:
		return ""
	}
}

// Profiles within a scope are alternatives; separate scopes all have to apply.
func combineFareProfiles(scopes ...[]string) ([]string, bool) {
	var profiles []string
	for _, scope := range scopes {
		if len(scope) == 0 {
			continue
		}
		if len(profiles) == 0 {
			profiles = scope
			continue
		}
		common := make([]string, 0, len(profiles))
		for _, profile := range profiles {
			for _, candidate := range scope {
				if profile == candidate {
					common = append(common, profile)
					break
				}
			}
		}
		if len(common) == 0 {
			return nil, false
		}
		profiles = common
	}
	return profiles, true
}
