package darwin

import (
	"context"
	"strings"
	"time"

	"github.com/rs/zerolog/log"
)

// Push Port v19 imports the Schedules v2 Association type (RDG P75301004
// section 3.3.2). NP is a vehicle working, never a passenger connection.
type association struct {
	Category   string                `xml:"category,attr"`
	TIPLOC     string                `xml:"tiploc,attr"`
	Cancelled  bool                  `xml:"isCancelled,attr"`
	Deleted    bool                  `xml:"isDeleted,attr"`
	Main       darwinWorkingEndpoint `xml:"main"`
	Associated darwinWorkingEndpoint `xml:"assoc"`
}

func processDarwinAssociation(ctx context.Context, a association, generatedAt, now time.Time) error {
	if a.Category != "NP" {
		return nil
	}
	a.Main.RID = strings.TrimSpace(a.Main.RID)
	a.Associated.RID = strings.TrimSpace(a.Associated.RID)
	return saveDarwinAssociation(ctx, darwinWorkingEdge{
		Main: a.Main, Associated: a.Associated, TIPLOC: strings.TrimSpace(a.TIPLOC), Removed: a.Cancelled || a.Deleted,
	}, generatedAt, now)
}

func dispatchDarwinAssociations(dispatcher workDispatcher, records []association, generatedAt, now time.Time) {
	for _, a := range records {
		if a.Category != "NP" || generatedAt.IsZero() {
			continue
		}
		dispatcher.Submit("association:"+strings.TrimSpace(a.Main.RID), func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := processDarwinAssociation(ctx, a, generatedAt, now); err != nil {
				log.Warn().Err(err).Str("rid", a.Main.RID).Msg("Failed to store Darwin train working")
			}
		})
	}
}
