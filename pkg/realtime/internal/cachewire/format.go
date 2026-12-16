package cachewire

const (
	MaxPayloadBytes      = 4 << 20
	maxCollectionEntries = 1 << 16
)

// Every collection entry uses at least a byte. Check the limit before the
// generated reader allocates a slice on behalf of a corrupted cache record.
func collectionFits(count uint32, remaining []byte) bool {
	return count <= maxCollectionEntries && uint64(count) <= uint64(len(remaining))
}
