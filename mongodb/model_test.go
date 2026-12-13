package mongodb

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

func TestRaw_ConvertAndEffectiveID(t *testing.T) {
	var nilRaw *Raw
	assert.Nil(t, nilRaw.Convert())

	var nilArgs *ExecArgs
	assert.Equal(t, "", nilArgs.EffectiveID())

	wm := mongo.NewInsertOneModel().SetDocument(bson.M{"_id": "x"})
	r := &Raw{
		ID:              "doc-1",
		Document:        bson.M{"_id": "doc-1", "name": "test"},
		Filter:          bson.M{"_id": "doc-1"},
		Update:          bson.M{"$set": bson.M{"name": "updated"}},
		WriteModel:      wm,
		Operation:       Update,
		MongoCollection: "items",
		Idempotent:      true,
	}
	args := r.Convert()
	require.NotNil(t, args)
	assert.Equal(t, "doc-1", args.EffectiveID())
	assert.Equal(t, "items", args.MongoCollection)
	assert.Equal(t, Update, args.Operation)
	assert.Equal(t, wm, args.WriteModel)
	assert.True(t, args.Idempotent)

	// Fallback to Document["_id"]
	args = (&Raw{Document: bson.M{"_id": 42}}).Convert()
	assert.Equal(t, "42", args.EffectiveID())

	// Fallback to Filter["_id"]
	args = (&Raw{Filter: bson.M{"_id": "f-99"}}).Convert()
	assert.Equal(t, "f-99", args.EffectiveID())

	// Empty when no _id anywhere
	args = (&Raw{Document: bson.M{"name": "anon"}}).Convert()
	assert.Equal(t, "", args.EffectiveID())
}
