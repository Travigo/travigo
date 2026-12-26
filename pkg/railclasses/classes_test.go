package railclasses

import "testing"

func TestCatalogueFleetSizes(t *testing.T) {
	for class, rules := range catalogue() {
		var size *int
		for _, r := range rules {
			if r.Data.FleetSize == nil {
				continue
			}
			if size != nil || r.Match.TrainLength != nil || *r.Data.FleetSize < 0 {
				t.Errorf("%s must have at most one non-negative fleet size on its base rule", class)
			}
			size = r.Data.FleetSize
		}
		switch class {
		case "gb-railclass-HST", "gb-railclass-499", "gb-railclass-141_144",
			"gb-railclass-150_153_155_156", "gb-railclass-158_168_170_175", "gb-railclass-220_221":
			if size != nil {
				t.Errorf("%s overlaps other fleets", class)
			}
		default:
			if size == nil {
				t.Errorf("%s has no fleet size", class)
			}
		}
	}
}
