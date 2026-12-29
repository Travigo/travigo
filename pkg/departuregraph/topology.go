package departuregraph

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/rs/zerolog/log"
	"github.com/travigo/travigo/pkg/ctdf"
)

const spatialCellDegrees = 0.01

type stopRecord struct {
	PrimaryRef  stringID
	Longitude   float32
	Latitude    float32
	HasLocation bool
}

type stopIdentifierRecord struct {
	Identifier stringID
	Stop       uint32
}

type spatialCell struct {
	Longitude int16
	Latitude  int16
}

type transferRecord struct {
	ToStop                   uint32
	Type                     uint8
	DistanceMetres           uint32
	WalkDurationSeconds      uint32
	MinChangeDurationSeconds uint32
	TotalDurationSeconds     uint32
}

// Kept as a named slice element so snapshot v5 can grow route/trip-specific
// transfer support without changing the compact unrestricted adjacency record.
type transferRestriction struct {
	Transfer     uint32
	FromRouteRef stringID
	ToRouteRef   stringID
	FromTripRef  stringID
	ToTripRef    stringID
}

type pendingTransferRestriction struct {
	fromRouteRef string
	toRouteRef   string
	fromTripRef  string
	toTripRef    string
}

type topologyTransfer struct {
	from           uint32
	record         transferRecord
	restrictionIdx int32
}

func (d *graphData) topologyReady() bool {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.validTopologyLocked()
}

// installTopologyLocked transfers a staged topology into the live graph's
// string table. Stop and transfer indices refer only to the staged stop array.
func (d *graphData) installTopologyLocked(staged *graphData) {
	remapStop := func(id stringID) stringID { return d.internStop(staged.stringView(id)) }
	remap := func(id stringID) stringID { return d.intern(staged.stringView(id)) }
	for i := range staged.Stops {
		staged.Stops[i].PrimaryRef = remapStop(staged.Stops[i].PrimaryRef)
	}
	for i := range staged.StopIdentifiers {
		staged.StopIdentifiers[i].Identifier = remapStop(staged.StopIdentifiers[i].Identifier)
	}
	sort.Slice(staged.StopIdentifiers, func(i, j int) bool {
		return staged.StopIdentifiers[i].Identifier < staged.StopIdentifiers[j].Identifier
	})
	for i := range staged.StopAliases {
		staged.StopAliases[i] = remapStop(staged.StopAliases[i])
	}
	for i := range staged.TransferRestrictions {
		r := &staged.TransferRestrictions[i]
		r.FromRouteRef, r.ToRouteRef = remap(r.FromRouteRef), remap(r.ToRouteRef)
		r.FromTripRef, r.ToTripRef = remap(r.FromTripRef), remap(r.ToTripRef)
	}
	d.Stops, d.StopIdentifiers, d.StopGrid = staged.Stops, staged.StopIdentifiers, staged.StopGrid
	d.StopAliasOffsets, d.StopAliases = staged.StopAliasOffsets, staged.StopAliases
	d.TransferOffsets, d.Transfers, d.TransferRestrictions = staged.TransferOffsets, staged.Transfers, staged.TransferRestrictions
	d.TopologyReady = staged.TopologyReady
	d.buildStopIndexByStringIDLocked()
	d.rebuildIncomingJourneyStateStopsLocked()
}

func (d *graphData) validTopologyLocked() bool {
	return d.TopologyReady && len(d.Stops) > 0 && len(d.StopIdentifiers) > 0 &&
		len(d.TransferOffsets) == len(d.Stops)+1 &&
		len(d.StopAliasOffsets) == len(d.Stops)+1 &&
		d.TransferOffsets[len(d.Stops)] == uint32(len(d.Transfers)) &&
		d.StopAliasOffsets[len(d.Stops)] == uint32(len(d.StopAliases))
}

func (d *graphData) loadTopology(ctx context.Context, loader TopologyLoader) error {
	return d.buildTopology(ctx, loader, 0, false)
}

// A private refresh only needs the packed topology and string table for
// installTopologyLocked. Build request indexes once, on the serving graph.
func (d *graphData) buildTopology(ctx context.Context, loader TopologyLoader, previousTransfers int, staged bool) error {
	started := time.Now()
	d.checkpointMu.Lock()
	defer d.checkpointMu.Unlock()
	d.mu.Lock()
	d.ensureBuildIndexesLocked()
	d.Stops = nil
	d.StopIdentifiers = nil
	d.StopIndexByStringID = nil
	d.StopGrid = map[spatialCell][]uint32{}
	d.StopAliasOffsets = nil
	d.StopAliases = nil
	d.TransferOffsets = nil
	d.Transfers = nil
	d.TransferRestrictions = nil
	d.IncomingJourneyStateStops = nil
	d.ReverseTransferOffsets = nil
	d.ReverseTransferOrigins = nil
	d.ArrivalPatternOffsets = nil
	d.ArrivalPatterns = nil
	d.StaticPatterns = nil
	d.StaticPatternStops = nil
	d.StaticRoutingReady = false
	d.TopologyReady = false
	d.mu.Unlock()

	internStop := d.internStop
	if staged {
		internStop = d.intern
	}
	identifierToStop := map[string]uint32{}
	const stopBatchSize = 1000
	pendingStops := make([]*ctdf.Stop, 0, stopBatchSize)
	flushStops := func() {
		if len(pendingStops) == 0 {
			return
		}
		d.mu.Lock()
		for _, stop := range pendingStops {
			index := uint32(len(d.Stops))
			record := stopRecord{PrimaryRef: internStop(stop.PrimaryIdentifier)}
			if stop.Location != nil && len(stop.Location.Coordinates) == 2 {
				record.Longitude = float32(stop.Location.Coordinates[0])
				record.Latitude = float32(stop.Location.Coordinates[1])
				record.HasLocation = true
				cell := cellForCoordinates(float64(record.Longitude), float64(record.Latitude))
				d.StopGrid[cell] = append(d.StopGrid[cell], index)
			}
			d.Stops = append(d.Stops, record)
			d.StopAliasOffsets = append(d.StopAliasOffsets, uint32(len(d.StopAliases)))
			for _, identifier := range stop.GetAllStopIDs() {
				if identifier == "" {
					continue
				}
				if _, exists := identifierToStop[identifier]; !exists || identifier == stop.PrimaryIdentifier {
					identifierToStop[identifier] = index
				}
				d.StopAliases = append(d.StopAliases, internStop(identifier))
			}
		}
		d.mu.Unlock()
		pendingStops = pendingStops[:0]
	}
	if err := loader.ScanStops(ctx, func(stop *ctdf.Stop) error {
		if stop == nil || stop.PrimaryIdentifier == "" {
			return nil
		}
		pendingStops = append(pendingStops, stop)
		if len(pendingStops) >= stopBatchSize {
			flushStops()
		}
		return nil
	}); err != nil {
		return fmt.Errorf("load journey graph stops: %w", err)
	}
	flushStops()
	if len(identifierToStop) == 0 {
		return fmt.Errorf("load journey graph stops: no valid stops found; topology will be retried")
	}

	// A growing slice temporarily retains both copies of millions of edges.
	// Bound the estimate if a refresh drops a large part of the network.
	capacity := max(len(d.Stops)*4, min(previousTransfers, len(d.Stops)*10))
	transfers := make([]topologyTransfer, 0, capacity)
	pendingRestrictions := make([]pendingTransferRestriction, 0)
	forbidden := map[[2]uint32]bool{}
	if err := loader.ScanTransfers(ctx, func(transfer *ctdf.StopTransfer) error {
		if transfer == nil || transfer.FromStopRef == "" || transfer.ToStopRef == "" {
			return nil
		}
		from, fromExists := identifierToStop[transfer.FromStopRef]
		to, toExists := identifierToStop[transfer.ToStopRef]
		if !fromExists || !toExists {
			return nil
		}
		key := [2]uint32{from, to}
		// Same-node rules are applied during boarding, not expanded as walks.
		// Keep the rule types that provide authoritative timing.
		if from == to && transfer.Type != ctdf.StopTransferTypeMinimumTime && transfer.Type != ctdf.StopTransferTypeTimed && transfer.Type != ctdf.StopTransferTypeInSeat {
			return nil
		}
		if transfer.Type == ctdf.StopTransferTypeForbidden {
			if transfer.FromRouteRef == "" && transfer.ToRouteRef == "" && transfer.FromTripRef == "" && transfer.ToTripRef == "" {
				forbidden[key] = true
			}
			return nil
		}
		total := transfer.TotalDurationSeconds
		if total <= 0 {
			total = transfer.WalkDurationSeconds + transfer.MinChangeDurationSeconds
		}
		// A zero-duration guaranteed or in-seat transfer is a real connection.
		if total <= 0 && transfer.Type != ctdf.StopTransferTypeTimed && transfer.Type != ctdf.StopTransferTypeInSeat {
			return nil
		}
		restrictionIdx := int32(-1)
		if transfer.FromRouteRef != "" || transfer.ToRouteRef != "" || transfer.FromTripRef != "" || transfer.ToTripRef != "" {
			restrictionIdx = int32(len(pendingRestrictions))
			pendingRestrictions = append(pendingRestrictions, pendingTransferRestriction{
				fromRouteRef: transfer.FromRouteRef,
				toRouteRef:   transfer.ToRouteRef,
				fromTripRef:  transfer.FromTripRef,
				toTripRef:    transfer.ToTripRef,
			})
		}
		transfers = append(transfers, topologyTransfer{
			from: from,
			record: transferRecord{
				ToStop:                   to,
				Type:                     packTransferType(transfer.Type),
				DistanceMetres:           positiveUint32(transfer.DistanceMetres),
				WalkDurationSeconds:      positiveUint32(transfer.WalkDurationSeconds),
				MinChangeDurationSeconds: positiveUint32(transfer.MinChangeDurationSeconds),
				TotalDurationSeconds:     positiveUint32(total),
			},
			restrictionIdx: restrictionIdx,
		})
		return nil
	}); err != nil {
		return fmt.Errorf("load journey graph transfers: %w", err)
	}

	restrictionOf := func(t topologyTransfer) pendingTransferRestriction {
		if t.restrictionIdx < 0 {
			return pendingTransferRestriction{}
		}
		return pendingRestrictions[t.restrictionIdx]
	}
	sort.Slice(transfers, func(i, j int) bool {
		if transfers[i].from == transfers[j].from {
			if transfers[i].record.ToStop == transfers[j].record.ToStop {
				ri, rj := restrictionOf(transfers[i]), restrictionOf(transfers[j])
				if ri.fromRouteRef != rj.fromRouteRef {
					return ri.fromRouteRef < rj.fromRouteRef
				}
				if ri.toRouteRef != rj.toRouteRef {
					return ri.toRouteRef < rj.toRouteRef
				}
				if ri.fromTripRef != rj.fromTripRef {
					return ri.fromTripRef < rj.fromTripRef
				}
				if ri.toTripRef != rj.toTripRef {
					return ri.toTripRef < rj.toTripRef
				}
				if transfers[i].record.Type != transfers[j].record.Type {
					return transfers[i].record.Type < transfers[j].record.Type
				}
				return transfers[i].record.TotalDurationSeconds < transfers[j].record.TotalDurationSeconds
			}
			return transfers[i].record.ToStop < transfers[j].record.ToStop
		}
		return transfers[i].from < transfers[j].from
	})

	d.mu.Lock()
	defer d.mu.Unlock()
	d.StopIdentifiers = make([]stopIdentifierRecord, 0, len(identifierToStop))
	for identifier, stop := range identifierToStop {
		d.StopIdentifiers = append(d.StopIdentifiers, stopIdentifierRecord{Identifier: d.StringIDs[identifier], Stop: stop})
	}
	sort.Slice(d.StopIdentifiers, func(i, j int) bool { return d.StopIdentifiers[i].Identifier < d.StopIdentifiers[j].Identifier })
	if !staged {
		d.buildStopIndexByStringIDLocked()
	}
	d.TransferOffsets = make([]uint32, len(d.Stops)+1)
	d.StopAliasOffsets = append(d.StopAliasOffsets, uint32(len(d.StopAliases)))
	type transferIdentity struct {
		from, to uint32
		kind     uint8
		restrict pendingTransferRestriction
	}
	var previous transferIdentity
	previousSet := false
	d.Transfers = make([]transferRecord, 0, len(transfers))
	transferIndex := 0
	for stopIndex := range d.Stops {
		d.TransferOffsets[stopIndex] = uint32(len(d.Transfers))
		for transferIndex < len(transfers) && transfers[transferIndex].from == uint32(stopIndex) {
			transfer := transfers[transferIndex]
			transferIndex++
			key := [2]uint32{transfer.from, transfer.record.ToStop}
			r := restrictionOf(transfer)
			identity := transferIdentity{
				from: transfer.from, to: transfer.record.ToStop, kind: transfer.record.Type, restrict: r,
			}
			if forbidden[key] || (previousSet && identity == previous) {
				continue
			}
			transferOffset := uint32(len(d.Transfers))
			d.Transfers = append(d.Transfers, transfer.record)
			if transfer.restrictionIdx >= 0 {
				d.TransferRestrictions = append(d.TransferRestrictions, transferRestriction{
					Transfer:     transferOffset,
					FromRouteRef: d.intern(r.fromRouteRef), ToRouteRef: d.intern(r.toRouteRef),
					FromTripRef: d.intern(r.fromTripRef), ToTripRef: d.intern(r.toTripRef),
				})
			}
			previous = identity
			previousSet = true
		}
	}
	d.TransferOffsets[len(d.Stops)] = uint32(len(d.Transfers))
	d.Transfers = clipExact(d.Transfers)
	if staged {
		d.StringIDs = nil
	} else {
		d.rebuildIncomingJourneyStateStopsLocked()
	}
	d.TopologyReady = true
	if len(d.CompleteDays) > 0 {
		d.buildStaticRoutingIndexesLocked()
		d.sealBuildIndexesLocked()
	}
	log.Info().
		Int("stops", len(d.Stops)).
		Int("stop_identifiers", len(d.StopIdentifiers)).
		Int("transfer_edges", len(d.Transfers)).
		Dur("duration", time.Since(started)).
		Msg("Journey graph topology loaded")
	return nil
}

func (d *graphData) rebuildIncomingJourneyStateStopsLocked() {
	d.IncomingJourneyStateStops = make([]bool, len(d.Stops))
	if len(d.TransferOffsets) != len(d.Stops)+1 {
		return
	}
	queue := make([]uint32, 0, len(d.TransferRestrictions))
	stop := 0
	for _, restriction := range d.TransferRestrictions {
		for stop < len(d.Stops) && restriction.Transfer >= d.TransferOffsets[stop+1] {
			stop++
		}
		if stop < len(d.Stops) && restriction.Transfer >= d.TransferOffsets[stop] && !d.IncomingJourneyStateStops[stop] {
			d.IncomingJourneyStateStops[stop] = true
			queue = append(queue, uint32(stop))
		}
	}

	// Same-stop and platform-alias edges preserve the incoming journey. Keep
	// that identity at every stop that can reach a restricted transfer through
	// one of those equivalence edges, not just at the restricted edge itself.
	reverseCounts := make([]uint32, len(d.Stops))
	for origin := range d.Stops {
		for index := d.TransferOffsets[origin]; index < d.TransferOffsets[origin+1]; index++ {
			transfer := d.Transfers[index]
			if int(transfer.ToStop) < len(d.Stops) && isEquivalenceTransfer(unpackTransferType(transfer.Type)) {
				reverseCounts[transfer.ToStop]++
			}
		}
	}
	reverseOffsets := offsetsForCounts(reverseCounts)
	reverseOrigins := make([]uint32, reverseOffsets[len(d.Stops)])
	reverseCursors := append([]uint32(nil), reverseOffsets[:len(d.Stops)]...)
	for origin := range d.Stops {
		for index := d.TransferOffsets[origin]; index < d.TransferOffsets[origin+1]; index++ {
			transfer := d.Transfers[index]
			if int(transfer.ToStop) >= len(d.Stops) || !isEquivalenceTransfer(unpackTransferType(transfer.Type)) {
				continue
			}
			reverseOrigins[reverseCursors[transfer.ToStop]] = uint32(origin)
			reverseCursors[transfer.ToStop]++
		}
	}
	for cursor := 0; cursor < len(queue); cursor++ {
		current := queue[cursor]
		for index := reverseOffsets[current]; index < reverseOffsets[current+1]; index++ {
			origin := reverseOrigins[index]
			if !d.IncomingJourneyStateStops[origin] {
				d.IncomingJourneyStateStops[origin] = true
				queue = append(queue, origin)
			}
		}
	}
}

func (d *graphData) stopIndex(identifier string) (uint32, bool) {
	id, exists := d.StopIDs[identifier]
	if !exists {
		return 0, false
	}
	return d.stopIndexForStringID(id)
}

func (d *graphData) stopIndexForStringID(identifier stringID) (uint32, bool) {
	if int(identifier) >= len(d.StopIndexByStringID) {
		return 0, false
	}
	stop := d.StopIndexByStringID[identifier]
	return stop, stop != math.MaxUint32
}

func (d *graphData) buildStopIndexByStringIDLocked() {
	d.StopIndexByStringID = make([]uint32, d.stringCount())
	for index := range d.StopIndexByStringID {
		d.StopIndexByStringID[index] = math.MaxUint32
	}
	for _, identifier := range d.StopIdentifiers {
		if int(identifier.Identifier) < len(d.StopIndexByStringID) {
			d.StopIndexByStringID[identifier.Identifier] = identifier.Stop
		}
	}
}

func cellForCoordinates(longitude, latitude float64) spatialCell {
	return spatialCell{
		Longitude: int16(math.Floor(longitude / spatialCellDegrees)),
		Latitude:  int16(math.Floor(latitude / spatialCellDegrees)),
	}
}

func positiveUint32(value int) uint32 {
	if value <= 0 {
		return 0
	}
	return uint32(value)
}

func packTransferType(value ctdf.StopTransferType) uint8 {
	switch value {
	case ctdf.StopTransferTypeSameStopGroup:
		return 2
	case ctdf.StopTransferTypePlatformAlias:
		return 3
	case ctdf.StopTransferTypeRecommended:
		return 4
	case ctdf.StopTransferTypeTimed:
		return 5
	case ctdf.StopTransferTypeMinimumTime:
		return 6
	case ctdf.StopTransferTypeInSeat:
		return 7
	default:
		return 1
	}
}

func unpackTransferType(value uint8) ctdf.StopTransferType {
	switch value {
	case 2:
		return ctdf.StopTransferTypeSameStopGroup
	case 3:
		return ctdf.StopTransferTypePlatformAlias
	case 4:
		return ctdf.StopTransferTypeRecommended
	case 5:
		return ctdf.StopTransferTypeTimed
	case 6:
		return ctdf.StopTransferTypeMinimumTime
	case 7:
		return ctdf.StopTransferTypeInSeat
	default:
		return ctdf.StopTransferTypeNearbyWalk
	}
}
