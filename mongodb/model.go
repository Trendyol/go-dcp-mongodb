package mongodb

import (
	"fmt"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
)

type OperationType string

const (
	Insert     OperationType = "insert"
	InsertOnly OperationType = "insert_only"
	Update     OperationType = "update"
	Delete     OperationType = "delete"
	Upsert     OperationType = "upsert"
)

type Model interface {
	Convert() *ExecArgs
}

// Raw describes a MongoDB bulk write action produced by a mapper.
type Raw struct {
	ID              string
	Document        bson.M
	Filter          bson.M
	Update          bson.M
	WriteModel      mongo.WriteModel
	Operation       OperationType
	MongoCollection string
	Idempotent      bool
}

// ExecArgs holds the normalized write payload consumed by the bulk processor.
type ExecArgs struct {
	ID              string
	Document        bson.M
	Filter          bson.M
	Update          bson.M
	WriteModel      mongo.WriteModel
	Operation       OperationType
	MongoCollection string
	Idempotent      bool
}

func (r *Raw) Convert() *ExecArgs {
	if r == nil {
		return nil
	}
	return &ExecArgs{
		ID:              r.ID,
		Document:        r.Document,
		Filter:          r.Filter,
		Update:          r.Update,
		WriteModel:      r.WriteModel,
		Operation:       r.Operation,
		MongoCollection: r.MongoCollection,
		Idempotent:      r.Idempotent,
	}
}

// EffectiveID returns the document identifier used for ordering and default filtering.
func (a *ExecArgs) EffectiveID() string {
	if a == nil {
		return ""
	}
	if a.ID != "" {
		return a.ID
	}
	if a.Document != nil {
		if id, ok := a.Document["_id"]; ok && id != nil {
			return fmt.Sprint(id)
		}
	}
	if a.Filter != nil {
		if id, ok := a.Filter["_id"]; ok && id != nil {
			return fmt.Sprint(id)
		}
	}
	return ""
}
