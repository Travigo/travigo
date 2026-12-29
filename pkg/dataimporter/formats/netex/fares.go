package netex

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataimporter/datasets"
	"github.com/travigo/travigo/pkg/dataimporter/fareversion"
	"golang.org/x/net/html/charset"
)

// Fares imports the BODS NeTEx fare profile into the shared CTDF fare model.
// It deliberately imports catalogue data only: ticket stock and availability
// are not represented by a published NeTEx price.
type Fares struct {
	documents       []*zip.File
	lineTariffEnd   time.Time
	root            *xmlNode
	xmlNames        map[string]string
	fareFrameCount  int
	SourceNamespace string
	SourceOperators []string
}

type xmlNode struct {
	Name  string
	Attrs []xmlAttribute
	Text  string
	// Store children by value to avoid one heap object per XML element in large
	// BODS archives.
	Children []xmlNode
}

type xmlAttribute struct {
	Name  string
	Value string
}

type netexDistanceMatrixElement struct {
	from          string
	to            string
	priceGroupIDs []string
}

type netexFareTablePrice struct {
	matrixID       string
	priceID        string
	originRef      string
	destinationRef string
}

func (node *xmlNode) UnmarshalXML(decoder *xml.Decoder, start xml.StartElement) error {
	return node.unmarshalXML(decoder, start, nil, nil)
}

func (node *xmlNode) unmarshalXML(decoder *xml.Decoder, start xml.StartElement, names map[string]string, fareFrameCount *int) error {
	node.Name = internXMLName(start.Name.Local, names)
	if fareFrameCount != nil && node.Name == "FareFrame" {
		(*fareFrameCount)++
	}
	node.Attrs = node.Attrs[:0]
	for _, attr := range start.Attr {
		node.Attrs = append(node.Attrs, xmlAttribute{Name: internXMLName(attr.Name.Local, names), Value: attr.Value})
	}
	var textBuilder strings.Builder
	textFragments := 0
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.StartElement:
			if node.Name == "ServiceFrame" && value.Name.Local == "scheduledStopPoints" {
				// Fare import uses ServiceFrame lines and groups, not its duplicate stop catalogue.
				if err := decoder.Skip(); err != nil {
					return err
				}
				continue
			}
			var child xmlNode
			if err := child.unmarshalXML(decoder, value, names, fareFrameCount); err != nil {
				return err
			}
			node.Children = append(node.Children, child)
		case xml.CharData:
			if len(value) == 0 {
				continue
			}
			if len(bytes.TrimSpace(value)) == 0 {
				// Pretty-printed BODS documents spend most of their text nodes on
				// indentation between child elements. Those nodes are not fare
				// data, and retaining them inflates the DOM for large archives.
				continue
			}
			if textFragments == 0 {
				node.Text = string(value)
			} else {
				if textFragments == 1 {
					textBuilder.Grow(len(node.Text) + len(value))
					textBuilder.WriteString(node.Text)
				}
				_, _ = textBuilder.Write(value)
			}
			textFragments++
		case xml.EndElement:
			if value.Name == start.Name {
				if textFragments > 1 {
					node.Text = textBuilder.String()
				}
				return nil
			}
		}
	}
}

func internXMLName(name string, names map[string]string) string {
	if names == nil {
		return name
	}
	if canonical := names[name]; canonical != "" {
		return canonical
	}
	names[name] = name
	return name
}

func (format *Fares) ParseFile(reader io.Reader) error {
	decoder := xml.NewDecoder(reader)
	decoder.CharsetReader = charset.NewReaderLabel
	var root xmlNode
	if format.xmlNames == nil {
		format.xmlNames = make(map[string]string)
	}
	initialFareFrameCount := format.fareFrameCount
	if err := format.decodeXMLRoot(decoder, &root); err != nil {
		return fmt.Errorf("parse NeTEx XML: %w", err)
	}
	if root.Name == "" {
		return fmt.Errorf("NeTEx document has no root element")
	}
	if strings.EqualFold(root.Name, "html") {
		return fmt.Errorf("BODS returned an HTML page instead of NeTEx fare data")
	}
	switch root.Name {
	case "PublicationDelivery", "CompositeFrame", "FareFrame", "ServiceFrame", "ResourceFrame":
	default:
		if format.fareFrameCount == initialFareFrameCount {
			return fmt.Errorf("XML document does not contain NeTEx fare data")
		}
	}
	if format.root == nil {
		format.root = &xmlNode{Name: "NeTExDocuments"}
	}
	format.root.Children = append(format.root.Children, root)
	return nil
}

func (format *Fares) decodeXMLRoot(decoder *xml.Decoder, root *xmlNode) error {
	firstToken := true
	for {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		switch value := token.(type) {
		case xml.StartElement:
			return root.unmarshalXML(decoder, value, format.xmlNames, &format.fareFrameCount)
		case xml.CharData:
			text := string(value)
			if firstToken {
				text = strings.TrimPrefix(text, "\uFEFF")
			}
			if strings.TrimSpace(text) != "" {
				return fmt.Errorf("unexpected character data before NeTEx document root")
			}
		}
		firstToken = false
	}
}

func (format *Fares) Import(dataset datasets.DataSet, datasource *ctdf.DataSourceReference) (datasets.DataImportReport, error) {
	if datasource == nil || datasource.FareVersionID == "" {
		return datasets.DataImportReport{}, fmt.Errorf("NeTEx fare import requires a candidate fare version")
	}
	writers := fareversion.NewInsertWriter(datasource)
	var report datasets.DataImportReport
	if len(format.documents) == 0 {
		var err error
		report, err = format.importPublications(dataset, datasource, writers)
		if err != nil {
			return report, err
		}
	} else {
		for i, entry := range format.documents {
			if err := datasource.GetImportContext().Err(); err != nil {
				return report, err
			}
			doc := Fares{SourceNamespace: fmt.Sprintf("%s:doc%d", format.SourceNamespace, i), SourceOperators: format.SourceOperators}
			if err := doc.parseMember(entry); err != nil {
				return report, err
			}
			if doc.root.Children[0].Name != "PublicationDelivery" {
				return report, fmt.Errorf("archive member %q is not a standalone NeTEx publication", entry.Name)
			}
			format.fareFrameCount += doc.fareFrameCount
			part, err := doc.importFrames(dataset, datasource, writers)
			if err != nil {
				return report, fmt.Errorf("archive member %q: %w", entry.Name, err)
			}
			mergeFareReport(&report, part)
		}
	}
	return report, writers.Flush()
}

func isLineFareOffer(root *xmlNode) bool {
	return root.Name == "PublicationDelivery" && strings.Contains(nodeAttr(firstRef(root, "TypeOfFrameRef"), "ref"), "UK_PI_LINE_FARE_OFFER:")
}

// UK line offers are standalone publications. Even within one archive the
// same zone and price IDs can describe different lines, directions and dates.
// Keep modular documents together so their cross-file references still work.
func (format *Fares) importPublications(dataset datasets.DataSet, datasource *ctdf.DataSourceReference, writers *fareversion.Writer) (datasets.DataImportReport, error) {
	if format.root == nil {
		return format.importFrames(dataset, datasource, writers)
	}
	var report datasets.DataImportReport
	shared := xmlNode{Name: "NeTExDocuments"}
	// Group successive publications of the same directional fare table.
	// Stagecoach supplies a new FromDate without closing the previous one.
	type series struct{ frame, tariff, table, firstZone string }
	type revision struct {
		index int
		from  time.Time
	}
	revisions := map[series][]revision{}
	var lines []int
	for i := range format.root.Children {
		root := &format.root.Children[i]
		if !isLineFareOffer(root) {
			shared.Children = append(shared.Children, *root)
			continue
		}
		lines = append(lines, i)
		tariffs := findNodes(root, "Tariff")
		tables := findNodes(root, "FareTable")
		frames := findNodes(root, "CompositeFrame")
		zones := findNodes(root, "FareZone")
		if len(tariffs) != 1 || len(tables) != 1 || len(frames) == 0 || len(zones) == 0 {
			continue
		}
		key := series{nodeAttr(frames[0], "id"), nodeAttr(tariffs[0], "id"), nodeAttr(tables[0], "id"), nodeAttr(zones[0], "id")}
		from, _, err := nodeDate(tariffs[0], "FromDate")
		if err == nil && !from.IsZero() && key.frame != "" && key.table != "" {
			revisions[key] = append(revisions[key], revision{i, from})
		}
	}
	ends := map[int]time.Time{}
	for _, versions := range revisions {
		slices.SortFunc(versions, func(a, b revision) int { return b.from.Compare(a.from) })
		var next, latest time.Time
		for _, v := range versions {
			if !v.from.Equal(latest) {
				next, latest = latest, v.from
			}
			ends[v.index] = next
		}
	}
	for _, i := range lines {
		doc := Fares{
			root:            &format.root.Children[i],
			SourceNamespace: fmt.Sprintf("%s:doc%d", format.SourceNamespace, i),
			SourceOperators: format.SourceOperators,
			lineTariffEnd:   ends[i],
		}
		part, err := doc.importFrames(dataset, datasource, writers)
		if err != nil {
			return report, fmt.Errorf("line offer %d: %w", i, err)
		}
		mergeFareReport(&report, part)
	}
	if len(shared.Children) > 0 {
		doc := *format
		doc.root = &shared
		part, err := doc.importFrames(dataset, datasource, writers)
		if err != nil {
			return report, err
		}
		mergeFareReport(&report, part)
	}
	return report, nil
}

func (format *Fares) importFrames(dataset datasets.DataSet, datasource *ctdf.DataSourceReference, writers *fareversion.Writer) (datasets.DataImportReport, error) {
	if format.root == nil {
		return datasets.DataImportReport{}, fmt.Errorf("NeTEx document has not been parsed")
	}
	frames, serviceFrames, resourceFrames := findFareImportFrames(format.root)
	if len(frames) == 0 {
		return datasets.DataImportReport{}, fmt.Errorf("NeTEx document set contains no FareFrame")
	}
	datasource.OriginalFormat = string(datasets.DataSetFormatNetExFares)
	recordWithIdentifier := func(sourceID, identifier string) ctdf.FareRecord {
		return ctdf.FareRecord{
			PrimaryIdentifier: identifier,
			DatasetID:         dataset.Identifier,
			FareVersionID:     datasource.FareVersionID,
			SourceIdentifier:  format.scopeSourceID(sourceID),
			DataSource:        datasource,
			CreationDateTime:  time.Now(),
		}
	}
	baseRecord := func(kind, sourceID string) ctdf.FareRecord {
		scopedSourceID := format.scopeSourceID(sourceID)
		return recordWithIdentifier(sourceID, netexID(dataset.Identifier, kind, scopedSourceID))
	}
	legGroupRefs := make(map[string]string)
	legGroupRef := func(productRef string) string {
		if ref, exists := legGroupRefs[productRef]; exists {
			return ref
		}
		ref := netexID(dataset.Identifier, "leg-group", productRef)
		legGroupRefs[productRef] = ref
		return ref
	}
	report := datasets.DataImportReport{FareDataPresent: true}
	policy := collectFareEligibility(frames)
	filteredPackages, filteredProducts := map[string]bool{}, map[string]bool{}
	for _, frame := range frames {
		for _, product := range append(findNodes(frame, "PreassignedFareProduct"), findNodes(frame, "AmountOfPriceUnitProduct")...) {
			if policy.excludes(product) {
				filteredProducts[format.scopeSourceID(nodeAttr(product, "id"))] = true
			}
		}
	}

	operatorGroups := map[string][]string{}
	for _, resourceFrame := range resourceFrames {
		for _, group := range findNodes(resourceFrame, "GroupOfOperators") {
			id := nodeAttr(group, "id")
			if id == "" {
				continue
			}
			for _, ref := range findNodes(group, "OperatorRef") {
				if operatorRef := nodeAttr(ref, "ref"); operatorRef != "" {
					operatorGroups[id] = append(operatorGroups[id], operatorRef)
				}
			}
		}
	}
	lineGroups := map[string][]string{}
	lineRouteRefs := map[string][]string{}
	for _, serviceFrame := range serviceFrames {
		for _, group := range findNodes(serviceFrame, "GroupOfLines") {
			id := nodeAttr(group, "id")
			if id == "" {
				continue
			}
			for _, ref := range findNodes(group, "LineRef") {
				if lineRef := nodeAttr(ref, "ref"); lineRef != "" {
					lineGroups[id] = append(lineGroups[id], lineRef)
				}
			}
		}
		for _, line := range findNodes(serviceFrame, "Line") {
			id := nodeAttr(line, "id")
			if id == "" {
				continue
			}
			refs := []string{id, netexReferenceLocalID(id)}
			if publicCode := nodeText(line, "PublicCode"); publicCode != "" {
				refs = append(refs, publicCode)
			}
			lineRouteRefs[id] = uniqueStrings(refs)
		}
	}

	locations := map[string]string{}
	for _, frame := range frames {
		for _, zone := range findNodes(frame, "FareZone") {
			sourceID := nodeAttr(zone, "id")
			if sourceID == "" {
				return report, fmt.Errorf("NeTEx FareZone has no id")
			}
			stopRefs := make([]string, 0)
			for _, stopRef := range findNodes(zone, "ScheduledStopPointRef") {
				atco := strings.TrimPrefix(nodeAttr(stopRef, "ref"), "atco:")
				if atco != "" {
					stopRefs = append(stopRefs, fmt.Sprintf(ctdf.GBStopIDFormat, atco))
				}
			}
			scopedSourceID := format.scopeSourceID(sourceID)
			locationRef := ctdf.FareLocationIdentifier(dataset.Identifier, ctdf.FareLocationTypeZone, scopedSourceID)
			location := &ctdf.FareLocation{
				FareRecord: baseRecord("location", sourceID),
				Name:       nodeText(zone, "Name"),
				Type:       ctdf.FareLocationTypeZone,
				StopRefs:   uniqueStrings(stopRefs),
			}
			location.PrimaryIdentifier = locationRef
			if err := writers.Add("fare_locations", locationRef, location); err != nil {
				return report, err
			}
			locations[scopedSourceID] = locationRef
			report.ImportedFareLocations++
			stageNumber := nodeText(zone, "PublicCode")
			if stageNumber == "" {
				for _, code := range findNodes(zone, "PrivateCode") {
					if strings.Contains(strings.ToLower(nodeAttr(code, "type")), "farestagenumber") {
						stageNumber = strings.TrimSpace(code.Text)
						break
					}
				}
			}
			if stageNumber != "" {
				stageRef := ctdf.FareLocationIdentifier(dataset.Identifier, ctdf.FareLocationTypeStage, format.scopeSourceID(stageNumber))
				stage := &ctdf.FareLocation{
					FareRecord: ctdf.FareRecord{
						PrimaryIdentifier: stageRef,
						DatasetID:         dataset.Identifier,
						FareVersionID:     datasource.FareVersionID,
						SourceIdentifier:  format.scopeSourceID(stageNumber),
						DataSource:        datasource,
						CreationDateTime:  time.Now(),
					},
					Name:        nodeText(zone, "Name"),
					Type:        ctdf.FareLocationTypeStage,
					StageNumber: stageNumber, SourceNamespace: format.SourceNamespace,
					StopRefs:  uniqueStrings(stopRefs),
					ParentRef: locationRef,
				}
				if err := writers.Add("fare_locations", stageRef, stage); err != nil {
					return report, err
				}
				report.ImportedFareLocations++
			}
		}
	}

	riderRefs := map[string]string{}
	for _, frame := range frames {
		for _, profile := range findNodes(frame, "UserProfile") {
			sourceID := nodeAttr(profile, "id")
			if policy.rejected[sourceID] {
				continue
			}
			name := nodeText(profile, "Name")
			if name == "" {
				name = nodeText(profile, "UserType")
			}
			if sourceID == "" || name == "" {
				continue
			}
			scopedSourceID := format.scopeSourceID(sourceID)
			if riderRefs[scopedSourceID] != "" {
				continue
			}
			riderRef := netexID(dataset.Identifier, "rider", scopedSourceID)
			minimumAge, err := nodeOptionalInt(profile, "MinimumAge")
			if err != nil {
				return report, fmt.Errorf("NeTEx user profile %q minimum age: %w", sourceID, err)
			}
			maximumAge, err := nodeOptionalInt(profile, "MaximumAge")
			if err != nil {
				return report, fmt.Errorf("NeTEx user profile %q maximum age: %w", sourceID, err)
			}
			rider := &ctdf.FareRiderCategory{
				FareRecord:     baseRecord("rider", sourceID),
				Name:           name,
				UserType:       nodeText(profile, "UserType"),
				MinimumAge:     minimumAge,
				MaximumAge:     maximumAge,
				ProofRequired:  strings.Join(nodeTexts(profile, "ProofRequired"), ", "),
				EligibilityURL: nodeText(profile, "URL"),
				IsDefault:      strings.EqualFold(nodeText(profile, "UserType"), "adult"),
			}
			rider.PrimaryIdentifier = riderRef
			if err := writers.Add("fare_rider_categories", riderRef, rider); err != nil {
				return report, err
			}
			riderRefs[scopedSourceID] = riderRef
			report.ImportedFareRiderCategories++
		}
		for _, rightType := range []string{"SaleDiscountRight", "CappedDiscountRight", "UsageDiscountRight"} {
			for _, discountRight := range findNodes(frame, rightType) {
				if policy.excludes(discountRight) {
					continue
				}
				cardDetails := fareDiscountRightDetails(discountRight)
				if cardDetails.SourceID == "" {
					continue
				}
				if cardDetails.Name == "" {
					cardDetails.Name = cardDetails.SourceID
				}
				scopedSourceID := format.scopeSourceID(cardDetails.SourceID)
				cardSourceID := netexDiscountRightSourcePrefix(rightType) + ":" + scopedSourceID
				if riderRefs[cardSourceID] != "" {
					continue
				}
				riderRef := netexID(dataset.Identifier, "rider", cardSourceID)
				card := &ctdf.FareRiderCategory{
					FareRecord:     baseRecord("rider", cardSourceID),
					Name:           cardDetails.Name,
					UserType:       "discount_card",
					CardType:       cardDetails.ProductType,
					ProofRequired:  cardDetails.ProofRequired,
					EligibilityURL: cardDetails.EligibilityURL,
				}
				card.PrimaryIdentifier = riderRef
				if err := writers.Add("fare_rider_categories", riderRef, card); err != nil {
					return report, err
				}
				riderRefs[cardSourceID] = riderRef
				report.ImportedFareRiderCategories++
			}
		}
	}

	mediaRefs := map[string][]string{}
	type fareScope struct {
		routes, operators []string
		restricted        bool
	}
	resolveScope := func(node *xmlNode) fareScope {
		return fareScope{
			routes:     tariffRouteRefs(node, lineGroups, lineRouteRefs),
			operators:  tariffOperatorRefs(node, operatorGroups),
			restricted: hasUnsupportedFareCondition(node),
		}
	}
	packageScopes := map[string]fareScope{}
	packageNames := map[string]string{}
	packageConditions := map[string][]string{}
	packageRiders := map[string][]string{}
	salesPackageProducts := map[string][]string{}
	for _, frame := range frames {
		for _, salesPackage := range findNodes(frame, "SalesOfferPackage") {
			packageID := nodeAttr(salesPackage, "id")
			if packageID == "" {
				continue
			}
			scopedPackageID := format.scopeSourceID(packageID)
			productIDs := salesOfferProductRefs(salesPackage)
			restricted := policy.excludes(salesPackage)
			for _, productID := range productIDs {
				// Do not reinterpret a bundled price as if it sold only the public component.
				restricted = restricted || filteredProducts[format.scopeSourceID(productID)]
			}
			if restricted {
				filteredPackages[scopedPackageID] = true
				continue
			}
			packageScopes[scopedPackageID] = resolveScope(salesPackage)
			packageNames[scopedPackageID] = nodeText(salesPackage, "Name")
			salesPackageProducts[scopedPackageID] = productIDs
			packageRiders[scopedPackageID] = nodeRefValues(salesPackage, "UserProfileRef")
			for _, assignment := range findNodes(salesPackage, "DistributionAssignment") {
				for _, payment := range nodeTexts(assignment, "PaymentMethods") {
					packageConditions[scopedPackageID] = append(packageConditions[scopedPackageID], "Payment method: "+payment)
				}
				if channel := nodeText(assignment, "DistributionChannelType"); channel != "" {
					packageConditions[scopedPackageID] = append(packageConditions[scopedPackageID], "Sales channel: "+channel)
				}
			}
			packageConditions[scopedPackageID] = uniqueStrings(packageConditions[scopedPackageID])
			for _, documentRef := range findNodes(salesPackage, "TypeOfTravelDocumentRef") {
				documentID := nodeAttr(documentRef, "ref")
				if documentID == "" {
					continue
				}
				scopedDocumentID := format.scopeSourceID(documentID)
				mediaSourceID := scopedPackageID + "|" + scopedDocumentID
				mediaRef := netexID(dataset.Identifier, "media", mediaSourceID)
				media := &ctdf.FareMedia{
					FareRecord: baseRecord("media", mediaSourceID),
					Name:       fareMediaName(documentID),
					Type:       fareMediaType(documentID),
				}
				media.PrimaryIdentifier = mediaRef
				if err := writers.Add("fare_media", mediaRef, media); err != nil {
					return report, err
				}
				mediaRefs[scopedPackageID] = append(mediaRefs[scopedPackageID], mediaRef)
				report.ImportedFareMedia++
			}
		}
	}

	products := map[string]*ctdf.FareProduct{}
	productRiders := map[string][]string{}
	productScopes := map[string]fareScope{}
	for _, frame := range frames {
		for _, productNode := range append(findNodes(frame, "PreassignedFareProduct"), findNodes(frame, "AmountOfPriceUnitProduct")...) {
			sourceID := nodeAttr(productNode, "id")
			name := nodeText(productNode, "Name")
			if sourceID == "" || name == "" {
				return report, fmt.Errorf("NeTEx fare product must have an id and name")
			}
			productSourceID := format.scopeSourceID(sourceID)
			if filteredProducts[productSourceID] {
				continue
			}
			productType := productTypeFromNode(productNode)
			scope := resolveScope(productNode)
			// Some BODS products declare an ordinary adult profile but explicitly
			// require a discount card in the terms of travel.
			if strings.Contains(strings.ToLower(nodeText(productNode, "Description")), "available to jobcentre plus travel discount card holders") {
				scope.restricted = true
			}
			productScopes[productSourceID] = scope
			productRiders[productSourceID] = nodeRefValues(productNode, "UserProfileRef")
			productRef := netexID(dataset.Identifier, "product", productSourceID)
			product := &ctdf.FareProduct{
				FareRecord: baseRecord("product", sourceID),
				Name:       name,
				Type:       productType,
			}
			product.PrimaryIdentifier = productRef
			products[productSourceID] = product
			if err := writers.Add("fare_products", productRef, product); err != nil {
				return report, err
			}
			report.ImportedFareProducts++
		}
	}
	if len(products) == 0 && len(filteredProducts) == 0 {
		return report, fmt.Errorf("NeTEx FareFrame contains no supported fare products")
	}

	tariffs := map[string]*ctdf.FareTariff{}
	tariffScopes := map[string]fareScope{}
	for _, frame := range frames {
		for _, tariffNode := range findNodes(frame, "Tariff") {
			sourceID := nodeAttr(tariffNode, "id")
			if sourceID == "" {
				return report, fmt.Errorf("NeTEx Tariff has no id")
			}
			from, _, err := nodeDate(tariffNode, "FromDate")
			if err != nil {
				return report, fmt.Errorf("NeTEx Tariff %s FromDate: %w", sourceID, err)
			}
			to, toIsDate, err := nodeDate(tariffNode, "ToDate")
			if err != nil {
				return report, fmt.Errorf("NeTEx Tariff %s ToDate: %w", sourceID, err)
			}
			tariff := &ctdf.FareTariff{
				FareRecord:            baseRecord("tariff", sourceID),
				Name:                  nodeText(tariffNode, "Name"),
				UsageValidFrom:        from,
				UsageValidTo:          to,
				UsageValidToExclusive: exclusiveDateEnd(to, toIsDate),
				Currency:              frameCurrency(frame),
				Timezone:              "Europe/London",
			}
			scopedSourceID := format.scopeSourceID(sourceID)
			if to.IsZero() {
				tariff.UsageValidToExclusive = format.lineTariffEnd
			}
			tariff.PrimaryIdentifier = netexID(dataset.Identifier, "tariff", scopedSourceID)
			tariffs[scopedSourceID] = tariff
			// Simple tariff dates are enforced by the offer usage window.
			scope := resolveScope(tariffNode)
			if conditions := firstNode(tariffNode, "validityConditions"); conditions != nil && len(conditions.Children) == 1 {
				window := &conditions.Children[0]
				if window.Name == "ValidBetween" && simpleTariffWindow(window, from, to) {
					scope.restricted = unsupportedFareConditionExcept(tariffNode, window)
				}
			}
			tariffScopes[scopedSourceID] = scope
			if err := writers.Add("fare_tariffs", tariff.PrimaryIdentifier, tariff); err != nil {
				return report, err
			}
			report.ImportedFareTariffs++
		}
	}

	amounts := map[string]ctdf.FareMoney{}
	priceScopes := map[string]farePriceScope{}
	priceGroups := map[string][]string{}
	matrix := map[string]netexDistanceMatrixElement{}
	for _, frame := range frames {
		frameAmounts, err := readFareFrameAmounts(frame, format.scopeSourceID, priceScopes, policy)
		if err != nil {
			return report, err
		}
		for id, amount := range frameAmounts {
			amounts[id] = amount
		}
		for _, group := range findNodes(frame, "PriceGroup") {
			groupID := nodeAttr(group, "id")
			if groupID == "" {
				continue
			}
			priceGroups[format.scopeSourceID(groupID)] = farePriceIDs(group)
		}
		for _, element := range findNodes(frame, "DistanceMatrixElement") {
			id := nodeAttr(element, "id")
			from := nodeAttr(firstNode(element, "StartTariffZoneRef"), "ref")
			to := nodeAttr(firstNode(element, "EndTariffZoneRef"), "ref")
			if id != "" && from != "" && to != "" {
				groupIDs := make([]string, 0)
				for _, groupRef := range findNodes(element, "PriceGroupRef") {
					if groupID := nodeAttr(groupRef, "ref"); groupID != "" {
						groupIDs = append(groupIDs, groupID)
					}
				}
				matrix[format.scopeSourceID(id)] = netexDistanceMatrixElement{from: from, to: to, priceGroupIDs: uniqueStrings(groupIDs)}
			}
		}
	}

	// Build a price for each tariff/product/OD matrix pair. Fare tables may
	// repeat the same price in multiple cells; the compound id makes reimports
	// and repeated modular frames idempotent.
	seenRules := map[string]bool{}
	seenOffers := map[string]bool{}
	tableCount := 0
	filteredTables := 0
	matchedProductTableCount := 0
	unpricedTableCount := 0
	unmatchedProductTables := make([]string, 0)
	for _, frame := range frames {
		for scope := range scopedFareTables(frame) {
			table := scope.table
			tableCount++
			tableSourceID := format.scopeSourceID(nodeAttr(table, "id"))
			scopedPackageID := format.scopeSourceID(scope.packageID)
			if filteredPackages[scopedPackageID] || slices.ContainsFunc(scope.layers, policy.excludes) {
				filteredTables++
				continue
			}
			packageProducts := salesPackageProducts[scopedPackageID]
			productSourceID, err := fareTableProductSourceID(table, packageProducts)
			if err != nil {
				return report, fmt.Errorf("NeTEx fare table %q: %w", nodeAttr(table, "id"), err)
			}
			scopedProductID := format.scopeSourceID(productSourceID)
			// Only split purchase options that resolve to the same ticket.
			if len(scope.packageIDs) > 1 && (len(packageProducts) != 1 || packageProducts[0] != productSourceID) {
				scope.restricted = true
			}
			if filteredProducts[scopedProductID] {
				filteredTables++
				continue
			}
			product := products[scopedProductID]
			if product == nil {
				targets := fareTableTargetRefs(table)
				if len(targets) == 0 {
					targets = []string{"none"}
				}
				unmatchedProductTables = append(unmatchedProductTables, nodeAttr(table, "id")+"["+strings.Join(targets, ",")+"]")
				continue
			}
			matchedProductTableCount++
			tariffSourceID := nodeAttr(firstRef(table, "TariffRef"), "ref")
			var tariff *ctdf.FareTariff
			var restrictions fareScope
			if tariffSourceID == "" && len(tariffs) == 1 && len(matrix) > 0 && isLineFareOffer(format.root) {
				for id, candidate := range tariffs {
					tariff, restrictions = candidate, tariffScopes[id]
				}
			}
			if tariffSourceID != "" {
				tariff = tariffs[format.scopeSourceID(tariffSourceID)]
				restrictions = tariffScopes[format.scopeSourceID(tariffSourceID)]
			}
			if tariffSourceID != "" && tariff == nil {
				return report, fmt.Errorf("NeTEx fare table references unknown tariff %q", tariffSourceID)
			}
			userProfileIDs, eligible := combineFareProfiles(
				scope.riders, productRiders[scopedProductID],
				packageRiders[scopedPackageID],
			)
			if !eligible || scope.conflict {
				filteredTables++
				continue
			}
			tableRiderRefs := make([]string, 0, len(userProfileIDs))
			for _, userProfileID := range userProfileIDs {
				riderRef := riderRefs[format.scopeSourceID(userProfileID)]
				if riderRef == "" {
					return report, fmt.Errorf("NeTEx fare table references unknown user profile %q", userProfileID)
				}
				tableRiderRefs = append(tableRiderRefs, riderRef)
			}
			prices, err := fareTablePrices(table, matrix, priceGroups, locations, format.scopeSourceID)
			if err != nil {
				return report, err
			}
			if len(prices) == 0 {
				// Some complete publications explicitly prohibit every OD pair.
				if allMatrixPricesDenied(table) {
					filteredTables++
					continue
				}
				unpricedTableCount++
			}
			productScope, packageScope := productScopes[scopedProductID], packageScopes[scopedPackageID]
			routeRefs, routesOK := combineFareProfiles(restrictions.routes, productScope.routes, packageScope.routes)
			operatorRefs, operatorsOK := combineFareProfiles(restrictions.operators, productScope.operators, packageScope.operators)
			if !routesOK || !operatorsOK {
				filteredTables++
				continue
			}
			for _, layer := range scope.layers {
				var ok bool
				routeRefs, ok = combineFareProfiles(routeRefs, tariffRouteRefs(layer, lineGroups, lineRouteRefs))
				if !ok {
					scope.conflict = true
					break
				}
				operatorRefs, ok = combineFareProfiles(operatorRefs, tariffOperatorRefs(layer, operatorGroups))
				if !ok {
					scope.conflict = true
					break
				}
			}
			if scope.conflict {
				filteredTables++
				continue
			}
			if len(operatorRefs) == 0 {
				operatorRefs = append(operatorRefs, format.SourceOperators...)
			}
			if len(operatorRefs) == 0 {
				return report, fmt.Errorf("NeTEx tariff %q has no resolvable operator", tariffSourceID)
			}
			tableMediaRefs := mediaRefs[scopedPackageID]
			var unresolved []string
			if scope.restricted || restrictions.restricted || productScope.restricted || packageScope.restricted {
				unresolved = append(unresolved, "unsupported NeTEx validity or group condition")
			}
			tableRiderRefs = uniqueStrings(tableRiderRefs)
			operatorRefs = uniqueStrings(operatorRefs)
			tableMediaRefs = uniqueStrings(tableMediaRefs)
			tariffRef := ""
			if tariff != nil {
				tariffRef = tariff.PrimaryIdentifier
			}
			operatorRuleRefs := make([]string, 0, len(operatorRefs))
			for _, operatorRef := range operatorRefs {
				operatorRuleRefs = append(operatorRuleRefs, netexOperatorRef(operatorRef))
			}
			operatorRuleRefs = uniqueStrings(operatorRuleRefs)
			restrictionKey := strings.Join([]string{
				strings.Join(tableRiderRefs, "\x01"),
				strings.Join(routeRefs, "\x01"),
				strings.Join(operatorRuleRefs, "\x01"),
				strings.Join(tableMediaRefs, "\x01"),
				strings.Join(unresolved, "\x01"),
			}, "\x02")
			for _, price := range prices {
				scopedPriceID := format.scopeSourceID(price.priceID)
				priceScope := priceScopes[scopedPriceID]
				if priceScope.excluded {
					continue
				}
				applicableRiders := tableRiderRefs
				if len(priceScope.riders) > 0 {
					refs := make([]string, 0, len(priceScope.riders))
					for _, id := range priceScope.riders {
						ref := riderRefs[format.scopeSourceID(id)]
						if ref == "" {
							return report, fmt.Errorf("NeTEx fare price references unknown user profile %q", id)
						}
						refs = append(refs, ref)
					}
					var ok bool
					applicableRiders, ok = combineFareProfiles(tableRiderRefs, refs)
					if !ok {
						continue
					}
				}
				money, amountExists := amounts[scopedPriceID]
				if !amountExists {
					return report, fmt.Errorf("NeTEx fare table references unknown price %q", price.priceID)
				}
				sourceKey := strings.Join([]string{product.PrimaryIdentifier, tariffRef, tableSourceID, scopedPackageID, format.scopeSourceID(price.matrixID), scopedPriceID}, "\x00")
				offerRef := netexID(dataset.Identifier, "offer", sourceKey)
				if !seenOffers[offerRef] {
					seenOffers[offerRef] = true
					offer := &ctdf.FareOffer{
						FareRecord:            recordWithIdentifier(sourceKey, offerRef),
						TariffRef:             tariffRef,
						ProductRef:            product.PrimaryIdentifier,
						Price:                 money,
						Availability:          ctdf.FareAvailabilityUnknown,
						SalesOfferPackage:     packageNames[scopedPackageID],
						SalesConditions:       packageConditions[scopedPackageID],
						UsageValidFrom:        tariffDate(tariff, true),
						UsageValidTo:          tariffDate(tariff, false),
						UsageValidToExclusive: tariffDateExclusive(tariff),
					}
					if err := writers.Add("fare_offers", offerRef, offer); err != nil {
						return report, err
					}
					report.ImportedFareOffers++
				}
				ruleKey := strings.Join([]string{offerRef, price.originRef, price.destinationRef, restrictionKey}, "\x00")
				ruleRef := netexID(dataset.Identifier, "rule", format.scopeSourceID(ruleKey))
				if seenRules[ruleRef] {
					continue
				}
				seenRules[ruleRef] = true
				rule := &ctdf.FareLegRule{
					// SourceIdentifier must keep the feed namespace prefix: a
					// failed BODS dataset is discarded by deleting records whose
					// source identifier starts with that prefix.
					FareRecord:            recordWithIdentifier(ruleKey, ruleRef),
					LegGroupRef:           legGroupRef(product.PrimaryIdentifier),
					ProductRef:            product.PrimaryIdentifier,
					OfferRef:              offerRef,
					OriginRef:             price.originRef,
					DestinationRef:        price.destinationRef,
					RouteRefs:             routeRefs,
					OperatorRefs:          operatorRuleRefs,
					RiderRefs:             applicableRiders,
					MediaRefs:             tableMediaRefs,
					UnresolvedConstraints: unresolved,
				}
				if priceScope.restricted {
					rule.UnresolvedConstraints = append(rule.UnresolvedConstraints, "unsupported price validity")
				}
				if len(routeRefs) == 0 && (price.originRef == "" || price.destinationRef == "") {
					rule.UnresolvedConstraints = append(rule.UnresolvedConstraints, "unconfirmed service or zone coverage")
				}
				if err := writers.Add("fare_leg_rules", rule.PrimaryIdentifier, rule); err != nil {
					return report, err
				}
				report.ImportedFareRules++
			}
		}
	}
	if report.ImportedFareRules == 0 && (tableCount == 0 || tableCount != filteredTables) {
		if len(unmatchedProductTables) > 5 {
			unmatchedProductTables = append(unmatchedProductTables[:5], "...")
		}
		return report, fmt.Errorf("NeTEx fare frames contain no supported priced fare rules (products=%d, tables=%d, tablesWithSupportedProducts=%d, tablesWithoutPrices=%d, unmatchedTableTargets=%v)", len(products), tableCount, matchedProductTableCount, unpricedTableCount, unmatchedProductTables)
	}
	return report, nil
}

type netexSaleDiscountRightDetails struct {
	SourceID       string
	Name           string
	ProductType    string
	ProofRequired  string
	EligibilityURL string
}

func fareDiscountRightDetails(node *xmlNode) netexSaleDiscountRightDetails {
	productType := nodeAttr(node, "productType")
	if productType == "" {
		productType = node.Name
	} else {
		productType = node.Name + ": " + productType
	}
	return netexSaleDiscountRightDetails{
		SourceID:       nodeAttr(node, "id"),
		Name:           nodeText(node, "Name"),
		ProductType:    productType,
		ProofRequired:  strings.Join(nodeTexts(node, "ProofRequired"), ", "),
		EligibilityURL: nodeText(node, "URL"),
	}
}

func netexDiscountRightSourcePrefix(elementName string) string {
	return map[string]string{
		"SaleDiscountRight":   "sale-discount-right",
		"CappedDiscountRight": "capped-discount-right",
		"UsageDiscountRight":  "usage-discount-right",
	}[elementName]
}

func fareTableTargetRefs(table *xmlNode) []string {
	targets := make([]string, 0)
	for _, name := range []string{"PreassignedFareProductRef", "AmountOfPriceUnitProductRef", "CappedDiscountRightRef"} {
		for _, ref := range findNodes(table, name) {
			if id := nodeAttr(ref, "ref"); id != "" {
				targets = append(targets, name+"="+id)
			}
		}
	}
	return uniqueStrings(targets)
}

func fareTableProductSourceID(table *xmlNode, salesPackageProducts []string) (string, error) {
	productID := nodeAttr(firstRef(table, "PreassignedFareProductRef"), "ref")
	if productID == "" {
		productID = nodeAttr(firstRef(table, "AmountOfPriceUnitProductRef"), "ref")
	}
	if productID != "" {
		return productID, nil
	}
	salesPackageProducts = uniqueStrings(salesPackageProducts)
	switch len(salesPackageProducts) {
	case 0:
		return "", nil
	case 1:
		return salesPackageProducts[0], nil
	default:
		return "", fmt.Errorf("prices for a sales offer package containing multiple fare products are ambiguous")
	}
}

func salesOfferProductRefs(salesPackage *xmlNode) []string {
	productIDs := append(nodeRefValues(salesPackage, "PreassignedFareProductRef"), nodeRefValues(salesPackage, "AmountOfPriceUnitProductRef")...)
	return uniqueStrings(productIDs)
}

func fareFrameAmounts(frame *xmlNode, scopeSourceID func(string) string) (map[string]ctdf.FareMoney, error) {
	return readFareFrameAmounts(frame, scopeSourceID, nil, fareEligibility{})
}

func readFareFrameAmounts(frame *xmlNode, scopeSourceID func(string) string, scopes map[string]farePriceScope, policy fareEligibility) (map[string]ctdf.FareMoney, error) {
	amounts := make(map[string]ctdf.FareMoney)
	currency := frameCurrency(frame)
	for _, priceType := range []string{"FarePrice", "GeographicalIntervalPrice", "DistanceMatrixElementPrice", "TimeIntervalPrice"} {
		for _, price := range findNodes(frame, priceType) {
			id, amount := nodeAttr(price, "id"), nodeText(price, "Amount")
			if id == "" || amount == "" {
				continue
			}
			money, err := moneyFromDecimal(amount, currency)
			if err != nil {
				return nil, fmt.Errorf("NeTEx price %s: %w", id, err)
			}
			amounts[scopeSourceID(id)] = money
			if scopes != nil {
				scope := farePriceScope{
					riders:     nodeRefValues(price, "UserProfileRef"),
					excluded:   policy.excludes(price) || (price.Name == "DistanceMatrixElementPrice" && matrixPriceDenied(price)),
					restricted: hasUnsupportedFareCondition(price),
				}
				// Unresolved references on an individual price must never broaden
				// to the whole table when the price is referenced elsewhere.
				for _, kind := range []string{"LineRef", "GroupOfLinesRef", "OperatorRef", "GroupOfOperatorsRef"} {
					if firstRef(price, kind) != nil {
						scope.restricted = true
						break
					}
				}
				if scope.excluded || scope.restricted || len(scope.riders) > 0 {
					scopes[scopeSourceID(id)] = scope
				}
			}
		}
	}
	return amounts, nil
}

func findFareTables(root *xmlNode) []*xmlNode {
	tables := make([]*xmlNode, 0)
	var visit func(*xmlNode)
	visit = func(node *xmlNode) {
		if node.Name == "FareTable" {
			tables = append(tables, node)
			return
		}
		for index := range node.Children {
			visit(&node.Children[index])
		}
	}
	visit(root)
	return tables
}

func fareTablePrices(table *xmlNode, matrix map[string]netexDistanceMatrixElement, priceGroups map[string][]string, locations map[string]string, scopeSourceID func(string) string) ([]netexFareTablePrice, error) {
	cells := findNodes(table, "Cell")
	if len(cells) == 0 {
		cells = []*xmlNode{table}
	}
	prices := make([]netexFareTablePrice, 0)
	for _, cell := range cells {
		cellData := fareTableCellData(cell)
		matrixID := cellData.matrixID
		priceIDs := cellData.priceIDs
		groupIDs := cellData.groupIDs
		var matrixElement netexDistanceMatrixElement
		if matrixID != "" {
			var exists bool
			matrixElement, exists = matrix[scopeSourceID(matrixID)]
			if !exists {
				return nil, fmt.Errorf("NeTEx fare table references unknown distance matrix element %q", matrixID)
			}
			if len(groupIDs) == 0 && len(priceIDs) == 0 {
				groupIDs = append(groupIDs, matrixElement.priceGroupIDs...)
			}
		}
		for _, groupID := range uniqueStrings(groupIDs) {
			members, exists := priceGroups[scopeSourceID(groupID)]
			if !exists {
				return nil, fmt.Errorf("NeTEx fare table references unknown price group %q", groupID)
			}
			priceIDs = append(priceIDs, members...)
		}
		priceIDs = uniqueStrings(priceIDs)
		for _, priceID := range priceIDs {
			// BODS tables can inline a sequence of DistanceMatrixElementPrice
			// objects directly under FareTable. Each price carries its own matrix
			// reference, so using the first reference in the table for every price
			// collapses all of its origin/destination pairs onto one pair.
			priceMatrixID := matrixID
			if ref := cellData.matrixPriceRefs[priceID]; ref != "" {
				priceMatrixID = ref
			}
			priceMatrixElement := matrixElement
			if priceMatrixID != "" && priceMatrixID != matrixID {
				var exists bool
				priceMatrixElement, exists = matrix[scopeSourceID(priceMatrixID)]
				if !exists {
					return nil, fmt.Errorf("NeTEx fare price %q references unknown distance matrix element %q", priceID, priceMatrixID)
				}
			}
			entry := netexFareTablePrice{matrixID: priceMatrixID, priceID: priceID}
			if priceMatrixID != "" {
				entry.originRef = locations[scopeSourceID(priceMatrixElement.from)]
				entry.destinationRef = locations[scopeSourceID(priceMatrixElement.to)]
				if entry.originRef == "" || entry.destinationRef == "" {
					return nil, fmt.Errorf("NeTEx distance matrix %q references an unknown fare zone", priceMatrixID)
				}
			}
			prices = append(prices, entry)
		}
	}
	return prices, nil
}

type netexFareTableCellData struct {
	matrixID        string
	priceIDs        []string
	groupIDs        []string
	matrixPriceRefs map[string]string
}

func allMatrixPricesDenied(table *xmlNode) bool {
	prices := findNodes(table, "DistanceMatrixElementPrice")
	for _, price := range prices {
		if !matrixPriceDenied(price) {
			return false
		}
	}
	return len(prices) > 0
}

func matrixPriceDenied(price *xmlNode) bool {
	allowed := nodeText(price, "IsAllowed")
	return allowed == "false" || allowed == "0"
}

func fareTableCellData(root *xmlNode) netexFareTableCellData {
	var data netexFareTableCellData
	var farePriceRefs, geographicalPriceRefs, matrixPriceRefIDs, timeIntervalPriceRefs []string
	var farePrices, geographicalPrices, timeIntervalPrices, distanceMatrixPrices []string
	type matrixPriceContext struct {
		priceIDs  []string
		matrixIDs []string
	}
	var visit func(*xmlNode, *matrixPriceContext)
	visit = func(node *xmlNode, matrixContext *matrixPriceContext) {
		if node.Name == "DistanceMatrixElementPrice" {
			if matrixPriceDenied(node) {
				return
			}
			context := &matrixPriceContext{}
			if id := nodeAttr(node, "id"); id != "" {
				context.priceIDs = append(context.priceIDs, id)
				if nodeText(node, "Amount") != "" {
					distanceMatrixPrices = append(distanceMatrixPrices, id)
				}
			}
			for index := range node.Children {
				visit(&node.Children[index], context)
			}
			for _, priceID := range context.priceIDs {
				for _, matrixID := range context.matrixIDs {
					if matrixID != "" {
						// Match duplicate IDs to the last inline amount, as fareFrameAmounts does.
						data.matrixPriceRefs[priceID] = matrixID
					}
				}
			}
			return
		}
		switch node.Name {
		case "FarePriceRef":
			ref := nodeAttr(node, "ref")
			farePriceRefs = append(farePriceRefs, ref)
			if matrixContext != nil && ref != "" {
				matrixContext.priceIDs = append(matrixContext.priceIDs, ref)
			}
		case "GeographicalIntervalPriceRef":
			ref := nodeAttr(node, "ref")
			geographicalPriceRefs = append(geographicalPriceRefs, ref)
			if matrixContext != nil && ref != "" {
				matrixContext.priceIDs = append(matrixContext.priceIDs, ref)
			}
		case "DistanceMatrixElementPriceRef":
			ref := nodeAttr(node, "ref")
			matrixPriceRefIDs = append(matrixPriceRefIDs, ref)
			if matrixContext != nil && ref != "" {
				matrixContext.priceIDs = append(matrixContext.priceIDs, ref)
			}
		case "TimeIntervalPriceRef":
			ref := nodeAttr(node, "ref")
			timeIntervalPriceRefs = append(timeIntervalPriceRefs, ref)
			if matrixContext != nil && ref != "" {
				matrixContext.priceIDs = append(matrixContext.priceIDs, ref)
			}
		case "FarePrice":
			farePrices = append(farePrices, nodeAttr(node, "id"))
		case "GeographicalIntervalPrice":
			geographicalPrices = append(geographicalPrices, nodeAttr(node, "id"))
		case "TimeIntervalPrice":
			timeIntervalPrices = append(timeIntervalPrices, nodeAttr(node, "id"))
		case "PriceGroupRef":
			data.groupIDs = append(data.groupIDs, nodeAttr(node, "ref"))
		case "DistanceMatrixElementRef":
			ref := nodeAttr(node, "ref")
			if ref != "" {
				if data.matrixID == "" {
					data.matrixID = ref
				}
				if matrixContext != nil {
					if data.matrixPriceRefs == nil {
						data.matrixPriceRefs = make(map[string]string)
					}
					matrixContext.matrixIDs = append(matrixContext.matrixIDs, ref)
				}
			}
		}
		for index := range node.Children {
			visit(&node.Children[index], matrixContext)
		}
	}
	visit(root, nil)
	priceIDCount := len(farePriceRefs) + len(geographicalPriceRefs) + len(matrixPriceRefIDs) + len(timeIntervalPriceRefs)
	priceIDCount += len(farePrices) + len(geographicalPrices) + len(timeIntervalPrices) + len(distanceMatrixPrices)
	priceIDs := make([]string, 0, priceIDCount)
	priceIDs = append(priceIDs, farePriceRefs...)
	priceIDs = append(priceIDs, geographicalPriceRefs...)
	priceIDs = append(priceIDs, matrixPriceRefIDs...)
	priceIDs = append(priceIDs, timeIntervalPriceRefs...)
	priceIDs = append(priceIDs, farePrices...)
	priceIDs = append(priceIDs, geographicalPrices...)
	priceIDs = append(priceIDs, timeIntervalPrices...)
	priceIDs = append(priceIDs, distanceMatrixPrices...)
	data.priceIDs = uniqueStrings(priceIDs)
	data.groupIDs = uniqueStrings(data.groupIDs)
	return data
}

// farePriceIDs collects NeTEx price references and inline prices. FarePrice
// represents a flat fare; other price types can include an interval selector.
func farePriceIDs(root *xmlNode) []string {
	return fareTableCellData(root).priceIDs
}

func findNodes(root *xmlNode, name string) []*xmlNode {
	if root == nil {
		return nil
	}
	result := make([]*xmlNode, 0)
	var visit func(*xmlNode)
	visit = func(node *xmlNode) {
		if node.Name == name {
			result = append(result, node)
		}
		for index := range node.Children {
			visit(&node.Children[index])
		}
	}
	visit(root)
	return result
}

func findFareImportFrames(root *xmlNode) (fareFrames, serviceFrames, resourceFrames []*xmlNode) {
	var visit func(*xmlNode)
	visit = func(node *xmlNode) {
		switch node.Name {
		case "FareFrame":
			fareFrames = append(fareFrames, node)
		case "ServiceFrame":
			serviceFrames = append(serviceFrames, node)
		case "ResourceFrame":
			resourceFrames = append(resourceFrames, node)
		}
		for index := range node.Children {
			visit(&node.Children[index])
		}
	}
	visit(root)
	return fareFrames, serviceFrames, resourceFrames
}

func firstNode(root *xmlNode, name string) *xmlNode {
	for index := range root.Children {
		if root.Children[index].Name == name {
			return &root.Children[index]
		}
	}
	return nil
}

func firstRef(root *xmlNode, name string) *xmlNode {
	for _, node := range findNodes(root, name) {
		if nodeAttr(node, "ref") != "" {
			return node
		}
	}
	return nil
}

func nodeRefValues(root *xmlNode, name string) []string {
	values := make([]string, 0)
	for _, node := range findNodes(root, name) {
		if ref := nodeAttr(node, "ref"); ref != "" {
			values = append(values, ref)
		}
	}
	return uniqueStrings(values)
}

func nodeAttr(node *xmlNode, name string) string {
	if node == nil {
		return ""
	}
	for _, attr := range node.Attrs {
		if attr.Name == name {
			return strings.TrimSpace(attr.Value)
		}
	}
	return ""
}

func nodeText(root *xmlNode, name string) string {
	if root == nil {
		return ""
	}
	for index := range root.Children {
		if root.Children[index].Name == name {
			return strings.TrimSpace(root.Children[index].Text)
		}
	}
	return ""
}

func nodeTexts(root *xmlNode, name string) []string {
	values := make([]string, 0)
	for _, node := range findNodes(root, name) {
		if value := strings.TrimSpace(node.Text); value != "" {
			values = append(values, value)
		}
	}
	return uniqueStrings(values)
}

func nodeOptionalInt(root *xmlNode, name string) (*int, error) {
	value := nodeText(root, name)
	if value == "" {
		return nil, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return nil, fmt.Errorf("invalid integer %q", value)
	}
	return &parsed, nil
}

func simpleTariffWindow(window *xmlNode, from, to time.Time) bool {
	if from.IsZero() && to.IsZero() {
		return false
	}
	var start, end bool
	for _, child := range window.Children {
		switch child.Name {
		case "FromDate":
			if start || from.IsZero() || child.Text == "" || len(child.Children) > 0 {
				return false
			}
			start = true
		case "ToDate":
			if end || to.IsZero() || child.Text == "" || len(child.Children) > 0 {
				return false
			}
			end = true
		default:
			return false
		}
	}
	return start || end
}

func nodeDate(root *xmlNode, name string) (time.Time, bool, error) {
	value := nodeDescText(root, name)
	if value == "" {
		return time.Time{}, false, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, false, nil
		}
	}
	// NeTEx timezone-less dates and dateTimes in the UK fare profile use UK
	// local calendar time. Keep date-only precision so end dates remain
	// inclusive without treating every midnight instant as a whole day.
	location, err := time.LoadLocation("Europe/London")
	if err != nil {
		location = time.UTC
	}
	if parsed, parseErr := time.ParseInLocation("2006-01-02", value, location); parseErr == nil {
		return parsed, true, nil
	}
	for _, layout := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05"} {
		if parsed, parseErr := time.ParseInLocation(layout, value, location); parseErr == nil {
			return parsed, false, nil
		}
	}
	return time.Time{}, false, fmt.Errorf("invalid date %q", value)
}

func exclusiveDateEnd(date time.Time, dateOnly bool) time.Time {
	if date.IsZero() || !dateOnly {
		return time.Time{}
	}
	return date.AddDate(0, 0, 1)
}

func nodeDescText(root *xmlNode, name string) string {
	for _, node := range findNodes(root, name) {
		return strings.TrimSpace(node.Text)
	}
	return ""
}

func frameCurrency(frame *xmlNode) string {
	currency := nodeDescText(frame, "DefaultCurrency")
	if currency == "" {
		currency = "GBP"
	}
	return currency
}

func moneyFromDecimal(value, currency string) (ctdf.FareMoney, error) {
	parts := strings.Split(strings.TrimSpace(value), ".")
	if len(parts) > 2 || parts[0] == "" {
		return ctdf.FareMoney{}, fmt.Errorf("invalid decimal amount %q", value)
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 || strings.HasPrefix(parts[0], "-") {
		return ctdf.FareMoney{}, fmt.Errorf("invalid decimal amount %q", value)
	}
	fraction := ""
	if len(parts) == 2 {
		fraction = strings.TrimRight(parts[1], "0")
	}
	if strings.ContainsAny(fraction, "+-") {
		return ctdf.FareMoney{}, fmt.Errorf("invalid decimal amount %q", value)
	}
	if len(fraction) > 2 {
		return ctdf.FareMoney{}, fmt.Errorf("amount %q has more than two decimal places", value)
	}
	for len(fraction) < 2 {
		fraction += "0"
	}
	minor := int64(0)
	if fraction != "" {
		minor, err = strconv.ParseInt(fraction, 10, 64)
		if err != nil {
			return ctdf.FareMoney{}, fmt.Errorf("invalid decimal amount %q", value)
		}
	}
	if whole > (int64(^uint64(0)>>1)-minor)/100 {
		return ctdf.FareMoney{}, fmt.Errorf("amount %q overflows minor units", value)
	}
	money := ctdf.FareMoney{AmountMinor: whole*100 + minor, Currency: currency, Exponent: 2}
	if err := money.Validate(); err != nil {
		return ctdf.FareMoney{}, err
	}
	return money, nil
}

func productTypeFromNode(node *xmlNode) ctdf.FareProductType {
	switch strings.ToLower(nodeText(node, "ProductType")) {
	case "singletrip", "shorttrip", "timelimitedsingletrip", "multisteptrip":
		return ctdf.FareProductTypeSingleRide
	case "dayreturntrip", "periodreturntrip":
		return ctdf.FareProductTypeReturn
	case "daypass":
		return ctdf.FareProductTypePass
	case "periodpass":
		return ctdf.FareProductTypeSeason
	case "tripcarnet", "passcarnet":
		return ctdf.FareProductTypeMultiTrip
	default:
		return ctdf.FareProductTypeOther
	}
}

func fareMediaType(documentID string) ctdf.FareMediaType {
	value := strings.ToLower(netexReferenceLocalID(documentID))
	switch {
	case strings.Contains(value, "paper"):
		return ctdf.FareMediaTypePaper
	case strings.Contains(value, "mobile"), strings.Contains(value, "app"), strings.Contains(value, "m_ticket"), strings.Contains(value, "mticket"):
		return ctdf.FareMediaTypeApp
	case strings.Contains(value, "contactless"):
		return ctdf.FareMediaTypeContactless
	case strings.Contains(value, "card"), strings.Contains(value, "smart"):
		return ctdf.FareMediaTypeTransitCard
	default:
		return ctdf.FareMediaTypeOther
	}
}

func fareMediaName(documentID string) string {
	switch fareMediaType(documentID) {
	case ctdf.FareMediaTypePaper:
		return "Paper ticket"
	case ctdf.FareMediaTypeApp:
		return "App ticket"
	case ctdf.FareMediaTypeContactless:
		return "Contactless"
	case ctdf.FareMediaTypeTransitCard:
		return "Transit card"
	default:
		return netexReferenceLocalID(documentID)
	}
}

func netexID(datasetID, kind, sourceID string) string {
	hash := sha256.Sum256([]byte(sourceID))
	return fmt.Sprintf("%s-netex-%s-%s", datasetID, kind, hex.EncodeToString(hash[:]))
}

func (format *Fares) scopeSourceID(sourceID string) string {
	if format.SourceNamespace == "" {
		return sourceID
	}
	return format.SourceNamespace + ":" + sourceID
}

func netexOperatorRef(sourceID string) string {
	if strings.HasPrefix(sourceID, "gb-noc-") {
		return sourceID
	}
	code := strings.TrimPrefix(sourceID, "noc:")
	if separator := strings.Index(code, ":noc:"); separator >= 0 {
		code = code[:separator]
	}
	if code == "" {
		return ""
	}
	return "gb-noc-" + code
}

func uniqueStrings(values []string) []string {
	seen := map[string]bool{}
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			result = append(result, value)
		}
	}
	return result
}

func tariffDate(tariff *ctdf.FareTariff, start bool) time.Time {
	if tariff == nil {
		return time.Time{}
	}
	if start {
		return tariff.UsageValidFrom
	}
	return tariff.UsageValidTo
}

func tariffDateExclusive(tariff *ctdf.FareTariff) time.Time {
	if tariff == nil {
		return time.Time{}
	}
	return tariff.UsageValidToExclusive
}

func tariffRouteRefs(tariff *xmlNode, lineGroups, lineRouteRefs map[string][]string) []string {
	if tariff == nil {
		return nil
	}
	refs := make([]string, 0)
	for _, node := range findNodes(tariff, "LineRef") {
		if ref := nodeAttr(node, "ref"); ref != "" {
			refs = append(refs, lineIdentifiers(ref, lineRouteRefs)...)
		}
	}
	for _, node := range findNodes(tariff, "GroupOfLinesRef") {
		if ref := nodeAttr(node, "ref"); ref != "" {
			members := lineGroups[ref]
			if len(members) == 0 {
				// Retaining an unresolved group as a route restriction keeps it
				// from accidentally broadening into an operator-wide fare.
				refs = append(refs, lineIdentifiers(ref, lineRouteRefs)...)
			} else {
				for _, member := range members {
					refs = append(refs, lineIdentifiers(member, lineRouteRefs)...)
				}
			}
		}
	}
	return uniqueStrings(refs)
}

func lineIdentifiers(ref string, lineRouteRefs map[string][]string) []string {
	if aliases := lineRouteRefs[ref]; len(aliases) > 0 {
		return aliases
	}
	return uniqueStrings([]string{ref, netexReferenceLocalID(ref)})
}

func netexReferenceLocalID(ref string) string {
	if index := strings.LastIndex(ref, ":"); index >= 0 && index+1 < len(ref) {
		return ref[index+1:]
	}
	return ref
}

func tariffOperatorRefs(tariff *xmlNode, operatorGroups map[string][]string) []string {
	if tariff == nil {
		return nil
	}
	refs := make([]string, 0)
	for _, node := range findNodes(tariff, "OperatorRef") {
		if ref := nodeAttr(node, "ref"); ref != "" {
			refs = append(refs, ref)
		}
	}
	for _, node := range findNodes(tariff, "GroupOfOperatorsRef") {
		if ref := nodeAttr(node, "ref"); ref != "" {
			members := operatorGroups[ref]
			if len(members) == 0 {
				refs = append(refs, ref)
			} else {
				refs = append(refs, members...)
			}
		}
	}
	return uniqueStrings(refs)
}
