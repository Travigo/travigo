package developerapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"

	"go.mongodb.org/mongo-driver/bson/primitive"
)

func encodeCursor(cursor pageCursor) string {
	data, _ := json.Marshal(cursor)
	return base64.RawURLEncoding.EncodeToString(data)
}

func decodeCursor(value string) (pageCursor, error) {
	var cursor pageCursor
	data, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(data) > 256 {
		return cursor, errors.New("invalid cursor")
	}
	if err := json.Unmarshal(data, &cursor); err != nil || cursor.CreatedAt.IsZero() {
		return pageCursor{}, errors.New("invalid cursor")
	}
	if _, err := primitive.ObjectIDFromHex(cursor.ID); err != nil {
		return pageCursor{}, errors.New("invalid cursor")
	}
	return cursor, nil
}
