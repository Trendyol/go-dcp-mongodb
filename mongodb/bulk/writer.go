package bulk

import (
	"context"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// CollectionWriter abstracts *mongo.Collection BulkWrite for unit testing and custom instrumentation.
type CollectionWriter interface {
	BulkWrite(ctx context.Context, models []mongo.WriteModel, opts ...*options.BulkWriteOptions) (*mongo.BulkWriteResult, error)
}

// DatabaseWriter abstracts *mongo.Database collection access and client lifecycle.
type DatabaseWriter interface {
	Collection(name string) CollectionWriter
	Disconnect(ctx context.Context) error
}

type mongoDatabaseWriter struct {
	client     *mongo.Client
	database   *mongo.Database
	ownsClient bool
}

func newMongoDatabaseWriter(client *mongo.Client, dbName string, ownsClient bool) DatabaseWriter {
	if client == nil {
		return nil
	}
	return &mongoDatabaseWriter{
		client:     client,
		database:   client.Database(dbName),
		ownsClient: ownsClient,
	}
}

func (w *mongoDatabaseWriter) Collection(name string) CollectionWriter {
	return w.database.Collection(name)
}

func (w *mongoDatabaseWriter) Disconnect(ctx context.Context) error {
	if !w.ownsClient || w.client == nil {
		return nil
	}
	return w.client.Disconnect(ctx)
}
