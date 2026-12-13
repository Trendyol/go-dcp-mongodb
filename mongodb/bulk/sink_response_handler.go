package bulk

import (
	config "github.com/Trendyol/go-dcp-mongodb/configs"
	"github.com/Trendyol/go-dcp-mongodb/mongodb"
	"go.mongodb.org/mongo-driver/mongo"
)

// SinkResponseContext describes a single MongoDB write operation outcome passed to SinkResponseHandler.
type SinkResponseContext struct {
	Collection string
	Model      mongodb.Model
	WriteModel mongo.WriteModel
	Operation  mongodb.OperationType
	Err        error
}

// SinkResponseHandlerInitContext provides connector configuration during handler initialization.
type SinkResponseHandlerInitContext struct {
	Config *config.Config
}

// SinkResponseHandler receives per-write success and failure callbacks so applications can
// isolate per-document errors (for example schema validation or duplicate key errors) without
// aborting valid documents in the same batch. Panic inside OnError to abort without acking.
type SinkResponseHandler interface {
	OnSuccess(ctx *SinkResponseContext)
	OnError(ctx *SinkResponseContext)
}

// SinkResponseHandlerInit is an optional interface implemented by SinkResponseHandlers that need initialization.
type SinkResponseHandlerInit interface {
	OnInit(ctx *SinkResponseHandlerInitContext)
}

// SinkResponseHandlerCloser is an optional interface implemented by SinkResponseHandlers that hold resources.
type SinkResponseHandlerCloser interface {
	Close()
}
