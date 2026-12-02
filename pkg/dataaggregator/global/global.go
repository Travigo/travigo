package global

import (
	"github.com/travigo/travigo/pkg/dataaggregator"
	"github.com/travigo/travigo/pkg/dataaggregator/source/databaselookup"
	"github.com/travigo/travigo/pkg/dataaggregator/source/datasources"
	"github.com/travigo/travigo/pkg/dataaggregator/source/journeyplanner"
	"github.com/travigo/travigo/pkg/dataaggregator/source/localdepartureboard"
	"github.com/travigo/travigo/pkg/dataaggregator/source/tfl"
	"github.com/travigo/travigo/pkg/util"
)

func Setup() error {
	dataaggregator.GlobalAggregator = dataaggregator.Aggregator{}
	appKey, err := util.GetSecret("providers.uk.tfl.apiKey")
	if err != nil {
		return err
	}

	dataaggregator.GlobalAggregator.RegisterSource(tfl.Source{
		AppKey: appKey,
	})

	databaseLookupSource := databaselookup.Source{}
	databaseLookupSource.Setup()
	dataaggregator.GlobalAggregator.RegisterSource(databaseLookupSource)

	localdepartureboardSource := localdepartureboard.Source{}
	localdepartureboardSource.Setup()
	dataaggregator.GlobalAggregator.RegisterSource(localdepartureboardSource)

	journeyPlannerSource := journeyplanner.Source{}
	journeyPlannerSource.Setup()
	dataaggregator.GlobalAggregator.RegisterSource(journeyPlannerSource)
	dataaggregator.GlobalAggregator.RegisterSource(datasources.Source{})
	return nil
}
