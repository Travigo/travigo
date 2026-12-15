package netex

import (
	"strings"
	"testing"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
)

func TestFareEligibilityUsesStructuredNeTExFields(t *testing.T) {
	f := &Fares{}
	for _, document := range []string{
		`<FareFrame>
			<PreassignedFareProduct id="adult"><Name>Advance Bus Company Single</Name><ProductType>singleTrip</ProductType></PreassignedFareProduct>
			<PreassignedFareProduct id="child"><UserProfileRef ref="child-profile"/></PreassignedFareProduct>
			<PreassignedFareProduct id="employee"><UserProfileRef ref="employee-profile"/></PreassignedFareProduct>
			<PreassignedFareProduct id="advance"><BookingArrangementsRef ref="advance-booking"/></PreassignedFareProduct>
			<BookingArrangements id="advance-booking"><PurchaseWindowRef ref="advance-window"/></BookingArrangements>
			<PreassignedFareProduct id="promo"><TicketType>promotion</TicketType></PreassignedFareProduct>
			<PreassignedFareProduct id="walkup"><PurchaseWindow><PurchaseWhen>advanceAndDayOfTravel</PurchaseWhen></PurchaseWindow></PreassignedFareProduct>
			<PreassignedFareProduct id="restricted"><BookingAccess>authorisedPublic</BookingAccess></PreassignedFareProduct>
			<CappedDiscountRight id="cap"><Name>Public cap</Name></CappedDiscountRight>
		</FareFrame>`,
		`<FareFrame>
			<UserProfile id="child-profile"><UserType>child</UserType></UserProfile>
			<UserProfile id="employee-profile"><UserType>employee</UserType></UserProfile>
			<PurchaseWindow id="advance-window"><PurchaseWhen>advanceOnly</PurchaseWhen></PurchaseWindow>
		</FareFrame>`,
	} {
		if err := f.ParseFile(strings.NewReader(document)); err != nil {
			t.Fatal(err)
		}
	}
	frames := findNodes(f.root, "FareFrame")
	policy := collectFareEligibility(frames)
	for _, node := range append(findNodes(frames[0], "PreassignedFareProduct"), findNodes(frames[0], "CappedDiscountRight")...) {
		id := nodeAttr(node, "id")
		expected := id == "employee" || id == "advance" || id == "promo" || id == "restricted"
		if got := policy.excludes(node); got != expected {
			t.Errorf("excludes(%s) = %v; want %v", id, got, expected)
		}
	}
}

func TestImportDoesNotWriteExcludedProductOrDependentTable(t *testing.T) {
	f := &Fares{}
	if err := f.ParseFile(strings.NewReader(`<FareFrame>
		<PreassignedFareProduct id="staff"><Name>Restricted single</Name><BookingAccess>staff</BookingAccess></PreassignedFareProduct>
		<SalesOfferPackage id="staff-package"><PreassignedFareProductRef ref="staff"/><TypeOfTravelDocumentRef ref="paper"/></SalesOfferPackage>
		<FareTable id="staff-prices"><SalesOfferPackageRef ref="staff-package"/><FarePrice id="a"><Amount>0.10</Amount></FarePrice></FareTable>
	</FareFrame>`)); err != nil {
		t.Fatal(err)
	}
	// This succeeds without any database: the selected records should never be added to the writer.
	report, err := f.Import(datasets.DataSet{Identifier: "fixture"}, &ctdf.DataSourceReference{FareVersionID: "candidate"})
	if err != nil {
		t.Fatal(err)
	}
	if !report.FareDataPresent || report.ImportedFareProducts != 0 || report.ImportedFareOffers != 0 || report.ImportedFareRules != 0 || report.ImportedFareMedia != 0 {
		t.Errorf("excluded fare produced records: %+v", report)
	}
}
