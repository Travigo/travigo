package detailswire

// Large valid collections grow as their elements are actually decoded.
const maxInitialItems = 1024

// Kept on writes until every reader can accept larger collections.
const maxCollectionEntries = 65536
