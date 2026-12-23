package query

import (
	"context"
	"time"

	"github.com/travigo/travigo/pkg/ctdf"
	"go.mongodb.org/mongo-driver/bson"
)

type DepartureBoard struct {
	Context         context.Context
	Stop            *ctdf.Stop
	DestinationStop *ctdf.Stop
	Count           int
	StartDateTime   time.Time
	Filter          *bson.M
	Type            ctdf.BoardType
}
