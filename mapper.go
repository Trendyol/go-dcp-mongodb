package dcpmongodb

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/Trendyol/go-dcp-mongodb/couchbase"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp/logger"
	"github.com/Trendyol/go-dcp/models"
	"go.mongodb.org/mongo-driver/bson"
)

var extJSONMarker = []byte(`"$`)

// Mapper maps a single Couchbase DCP event into zero or more MongoDB models.
type Mapper func(event couchbase.Event) []mongodb.Model

// BatchMapper maps an entire go-dcp micro-batch in a single call, returning one model slice per item.
type BatchMapper func(batch *models.Batch) [][]mongodb.Model

// DefaultMapper converts Couchbase mutations into MongoDB upserts (using _id = key)
// and deletions/expirations into MongoDB deletes.
func DefaultMapper(event couchbase.Event) []mongodb.Model {
	docID := string(event.Key)
	operation := determineOperation(event)

	if operation == mongodb.Delete {
		valueMap := bson.M{"_id": docID}
		if len(event.Value) > 0 {
			if parsed, err := parseEventValue(event.Value); err == nil {
				valueMap = parsed
				valueMap["_id"] = docID
			}
		}
		return []mongodb.Model{&mongodb.Raw{
			Document:  valueMap,
			Operation: mongodb.Delete,
			ID:        docID,
		}}
	}

	valueMap, err := parseEventValue(event.Value)
	if err != nil {
		logger.Log.Error(
			"failed to parse document",
			"key", docID,
			"collection", event.CollectionName,
			"error", err,
		)
		valueMap = bson.M{"value": string(event.Value)}
	}
	valueMap["_id"] = docID

	return []mongodb.Model{&mongodb.Raw{
		Document:  valueMap,
		Operation: operation,
		ID:        docID,
	}}
}

func parseEventValue(eventValue []byte) (bson.M, error) {
	if len(eventValue) == 0 {
		return make(bson.M), nil
	}

	// Preserve full MongoDB Extended JSON semantics ($date, $oid, $numberDecimal, etc.) when present.
	if bytes.Contains(eventValue, extJSONMarker) {
		valueMap := make(bson.M)
		err := bson.UnmarshalExtJSON(eventValue, false, &valueMap)
		return valueMap, err
	}

	var valueMap bson.M
	dec := json.NewDecoder(bytes.NewReader(eventValue))
	dec.UseNumber()
	if err := dec.Decode(&valueMap); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected trailing data after JSON document")
	}
	if valueMap == nil {
		return make(bson.M), nil
	}
	normalizeJSONNumbers(valueMap)
	return valueMap, nil
}

func normalizeJSONNumbers(m map[string]any) {
	for k, v := range m {
		m[k] = normalizeJSONValue(v)
	}
}

func normalizeJSONValue(v any) any {
	switch x := v.(type) {
	case json.Number:
		s := string(x)
		if !strings.ContainsAny(s, ".eE") {
			if i, err := strconv.ParseInt(s, 10, 64); err == nil {
				if i >= math.MinInt32 && i <= math.MaxInt32 {
					return int32(i)
				}
				return i
			}
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
		return s
	case map[string]any:
		normalizeJSONNumbers(x)
		return x
	case []any:
		for i, elem := range x {
			x[i] = normalizeJSONValue(elem)
		}
		return x
	default:
		return v
	}
}

func determineOperation(event couchbase.Event) mongodb.OperationType {
	switch {
	case event.IsDeleted || event.IsExpired:
		return mongodb.Delete
	case event.IsMutated:
		return mongodb.Upsert
	default:
		return mongodb.Insert
	}
}
