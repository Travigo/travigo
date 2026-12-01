package netex

import (
	"strings"

	"github.com/travigo/travigo/pkg/ctdf"
)

func netexAccessibility(node *xmlNode) *ctdf.AccessibilityProfile {
	assessment := netexOwnedAccessibilityAssessment(node)
	if assessment == nil {
		return nil
	}

	profile := &ctdf.AccessibilityProfile{
		MobilityImpairedAccess: ctdf.ParseAccessibilityStatus(nodeText(assessment, "MobilityImpairedAccess")),
		Note:                   firstNonEmpty(nodeText(assessment, "Note"), nodeText(assessment, "Description")),
		InformationURL:         firstNonEmpty(nodeText(assessment, "InfoUrl"), nodeText(assessment, "Url")),
	}
	limitations := firstNode(assessment, "limitations")
	if limitations == nil {
		limitations = assessment
	}
	profile.WheelchairAccess = netexCombinedStatus(limitations, "WheelchairAccess")
	profile.StepFreeAccess = netexCombinedStatus(limitations, "StepFreeAccess")
	profile.LiftFreeAccess = netexCombinedStatus(limitations, "LiftFreeAccess")
	profile.EscalatorFreeAccess = netexCombinedStatus(limitations, "EscalatorFreeAccess")
	profile.AudioInformation = netexCombinedStatus(limitations, "AudibleSignsAvailable")
	profile.VisualInformation = netexCombinedStatus(limitations, "VisualSignsAvailable")
	if profile.IsEmpty() {
		return nil
	}
	return profile
}

func netexOwnedAccessibilityAssessment(node *xmlNode) *xmlNode {
	var visit func(*xmlNode) *xmlNode
	visit = func(parent *xmlNode) *xmlNode {
		for index := range parent.Children {
			child := &parent.Children[index]
			if strings.EqualFold(child.Name, "AccessibilityAssessment") {
				return child
			}
			// Only descend through the assessment collection wrapper. Other
			// children may be independently assessed places such as entrances,
			// quays or boarding positions.
			if strings.EqualFold(child.Name, "AccessibilityAssessments") {
				if assessment := visit(child); assessment != nil {
					return assessment
				}
			}
			if strings.EqualFold(child.Name, "properties") {
				if assessment := visit(child); assessment != nil {
					return assessment
				}
			}
		}
		return nil
	}
	if node == nil {
		return nil
	}
	return visit(node)
}

func netexCombinedStatus(root *xmlNode, element string) ctdf.AccessibilityStatus {
	statuses := make([]ctdf.AccessibilityStatus, 0)
	for _, node := range findNodes(root, element) {
		status := ctdf.ParseAccessibilityStatus(strings.TrimSpace(node.Text))
		if status != "" {
			statuses = append(statuses, status)
		}
	}
	if len(statuses) == 0 {
		return ""
	}
	result := statuses[0]
	for _, status := range statuses[1:] {
		if status != result {
			return ctdf.AccessibilityStatusPartial
		}
	}
	return result
}
