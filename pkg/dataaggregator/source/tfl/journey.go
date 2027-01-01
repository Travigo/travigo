package tfl

import (
	"cmp"
	"context"
	"errors"
	"regexp"

	"github.com/travigo/travigo/pkg/ctdf"
	"github.com/travigo/travigo/pkg/dataaggregator/query"
	"github.com/travigo/travigo/pkg/dataaggregator/source"
	"github.com/travigo/travigo/pkg/realtime/realtimestore"
)

var tflJourneyRegex = regexp.MustCompile("realtime-tfl-.*")

func (s Source) JourneyQuery(journeyQuery query.Journey) (*ctdf.Journey, error) {
	if !tflJourneyRegex.MatchString(journeyQuery.PrimaryIdentifier) {
		return nil, source.UnsupportedSourceError
	}

	realtimeJourney, _ := realtimestore.FindByIdentifier(cmp.Or(journeyQuery.Context, context.Background()), journeyQuery.PrimaryIdentifier)

	if realtimeJourney == nil {
		return nil, errors.New("failed to find requested TfL journey")
	}

	return realtimeJourney.Journey, nil
}
