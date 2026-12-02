package developerapi

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"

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

func redisInt(value any) (int64, error) {
	switch number := value.(type) {
	case int64:
		return number, nil
	case int:
		return int64(number), nil
	case string:
		return strconv.ParseInt(number, 10, 64)
	case []byte:
		return strconv.ParseInt(string(number), 10, 64)
	default:
		return 0, errors.New("unexpected quota response value")
	}
}
