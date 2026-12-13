package main

import (
	dcpmongodb "github.com/Trendyol/go-dcp-mongodb"
	"github.com/Trendyol/go-dcp-mongodb/couchbase"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"github.com/Trendyol/go-dcp/logger"
	"go.mongodb.org/mongo-driver/bson"
)

func mapper(event couchbase.Event) []mongodb.Model {
	docID := string(event.Key)

	if event.IsDeleted || event.IsExpired {
		return []mongodb.Model{&mongodb.Raw{
			Document:  bson.M{"_id": docID},
			Operation: mongodb.Delete,
			ID:        docID,
		}}
	}

	valueMap, err := parseEventValue(event.Value)
	if err != nil {
		logger.Log.Error("failed to parse document", "key", docID, "collection", event.CollectionName, "error", err)
		return nil
	}

	valueMap["_id"] = docID
	valueMap["sourceCollection"] = event.CollectionName

	return []mongodb.Model{&mongodb.Raw{
		Document:  valueMap,
		Operation: mongodb.Upsert,
		ID:        docID,
	}}
}

func parseEventValue(eventValue []byte) (bson.M, error) {
	valueMap := make(bson.M)
	if len(eventValue) == 0 {
		return valueMap, nil
	}
	err := bson.UnmarshalExtJSON(eventValue, false, &valueMap)
	return valueMap, err
}

func main() {
	connector, err := dcpmongodb.NewConnectorBuilder("config.yml").
		SetMapper(mapper).
		Build()
	if err != nil {
		panic(err)
	}

	defer connector.Close()
	connector.Start()
}
