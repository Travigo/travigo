package query

import (
	"context"

	"go.mongodb.org/mongo-driver/bson"
)

type Journey struct {
	Context           context.Context
	PrimaryIdentifier string
}

func (j *Journey) ToBson() bson.M {
	if j.PrimaryIdentifier != "" {
		return bson.M{"primaryidentifier": j.PrimaryIdentifier}
	}

	return nil
}
