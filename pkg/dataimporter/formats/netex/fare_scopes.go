package netex

import "iter"

type farePriceScope struct {
	riders               []string
	excluded, restricted bool
}

// A price inherits its ancestors' conditions, never those of sibling cells.
// Keep the individual layers so line, operator and rider sets can be
// intersected after resolving references. Stream large matrices one row at a time.
type fareTableScope struct {
	table                *xmlNode
	packageID            string
	packageIDs           []string
	layers               []*xmlNode
	riders               []string
	conflict, restricted bool
}

func scopedFareTables(frame *xmlNode) iter.Seq[fareTableScope] {
	return func(yield func(fareTableScope) bool) {
		var visit func(*xmlNode, fareTableScope) bool
		visit = func(node *xmlNode, parent fareTableScope) bool {
			var children []*xmlNode

			// Keep containers such as pricesFor and includes, but separate nested
			// pricing scopes before any recursive reference lookup.
			var prune func(*xmlNode) xmlNode
			prune = func(n *xmlNode) xmlNode {
				out := *n
				out.Children = nil
				for i := range n.Children {
					child := &n.Children[i]
					switch child.Name {
					case "Cell", "FareTable":
						children = append(children, child)
					case "FarePrice":
						// Keep the inline price ID for matrix resolution. The amount,
						// rider and validity are read from the original price by ID.
						if nodeAttr(child, "id") != "" && nodeText(child, "Amount") != "" && firstRef(child, "DistanceMatrixElementRef") == nil {
							out.Children = append(out.Children, xmlNode{Name: child.Name, Attrs: child.Attrs})
						} else {
							out.Children = append(out.Children, prune(child))
						}
					default:
						out.Children = append(out.Children, prune(child))
					}
				}
				return out
			}
			local := prune(node)
			scope := parent
			if ids := nodeRefValues(&local, "SalesOfferPackageRef"); len(ids) > 0 {
				scope.packageIDs = ids
			}
			scope.layers = append(parent.layers[:len(parent.layers):len(parent.layers)], &local)
			scope.restricted = parent.restricted || hasUnsupportedFareCondition(&local) || ambiguousFareTargets(&local)
			var ok bool
			scope.riders, ok = combineFareProfiles(parent.riders, nodeRefValues(&local, "UserProfileRef"))
			scope.conflict = parent.conflict || !ok
			// Child declarations override their inherited product, package and tariff.
			table := local
			if parent.table != nil {
				if node.Name == "Cell" {
					table.Attrs = parent.table.Attrs
				}
				// Only inherit references. Copying the parent's pricing subtree
				// here would attach the parent's own prices to every child.
				table.Children = []xmlNode{local}
				for _, kind := range []string{"PreassignedFareProductRef", "AmountOfPriceUnitProductRef", "SalesOfferPackageRef", "TariffRef"} {
					if ref := firstRef(parent.table, kind); ref != nil && firstRef(&local, kind) == nil {
						table.Children = append(table.Children, *ref)
					}
				}
				table.Name = "FareTable"
			}
			scope.table = &table
			if len(children) == 0 || len(farePriceIDs(&local)) > 0 {
				packages := scope.packageIDs
				if len(packages) == 0 {
					packages = []string{""}
				}
				for _, id := range packages {
					scope.packageID = id
					if !yield(scope) {
						return false
					}
				}
			}
			for _, child := range children {
				if !visit(child, scope) {
					return false
				}
			}
			return true
		}
		for _, table := range findFareTables(frame) {
			if !visit(table, fareTableScope{}) {
				return
			}
		}
	}
}

// Preserve the distinction between a general fare and one whose declared
// travel conditions have no evaluator. Never infer restrictions from names.
func hasUnsupportedFareCondition(node *xmlNode) bool {
	return unsupportedFareConditionExcept(node, nil)
}

func unsupportedFareConditionExcept(node, evaluated *xmlNode) bool {
	if node == nil || node == evaluated {
		return false
	}
	switch node.Name {
	case "DayTypeRef", "DayType", "TimebandRef", "TimeBandRef", "Timeband", "TimeBand", "TimeIntervalRef", "TimeDemandTypeRef", "ValidityConditionRef", "ValidityCondition", "GroupTicket", "GroupTicketRef", "CompanionProfileRef", "GroupOfPassengers", "MinimumNumberOfPersons", "MaximumNumberOfPersons", "FareDemandFactorRef", "GeographicalIntervalRef", "ValidBetween", "ValidDuring", "TariffZoneRef", "FareZoneRef":
		return true
	}
	for i := range node.Children {
		if unsupportedFareConditionExcept(&node.Children[i], evaluated) {
			return true
		}
	}
	return false
}

// Sales packages can be separate ways to buy one product. Multiple
// products or tariffs still leave the price target ambiguous.
func ambiguousFareTargets(n *xmlNode) bool {
	return len(salesOfferProductRefs(n)) > 1 || len(nodeRefValues(n, "TariffRef")) > 1
}
