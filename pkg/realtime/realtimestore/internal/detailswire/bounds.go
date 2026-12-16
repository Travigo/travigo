package detailswire

// Bound amplification of malformed length prefixes independently of total bytes.
const maxCollectionEntries = 65536

// Every MessagePack element (and every map key) consumes at least one byte.
// Reject a count that cannot fit before reserving the collection.
func collectionFits(count uint32, remaining []byte) bool {
	return count <= maxCollectionEntries && uint64(count) <= uint64(len(remaining))
}
