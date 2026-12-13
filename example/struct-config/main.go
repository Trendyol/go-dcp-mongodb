package main

import (
	"time"

	dcpmongodb "github.com/Trendyol/go-dcp-mongodb"
	config "github.com/Trendyol/go-dcp-mongodb/configs"
	dcpConfig "github.com/Trendyol/go-dcp/config"
)

func main() {
	connector, err := dcpmongodb.NewConnectorBuilder(config.Config{
		MongoDB: config.MongoDB{
			Connection: config.Connection{
				URI:      "mongodb://localhost:27017",
				Database: "exampleDB",
			},
			CollectionMapping: map[string]string{
				"_default": "exampleCollection",
			},
			Batch: config.BatchConfig{
				TickerDuration:    time.Second,
				MessageCountLimit: 1000,
				ByteSizeLimit:     "10mb",
				ConcurrentRequest: 4,
			},
			ConnectionPool: config.ConnectionPool{
				MaxPoolSize:   100,
				MinPoolSize:   5,
				MaxIdleTimeMS: 300000,
			},
			Timeouts: config.Timeouts{
				ConnectTimeoutMS:         10000,
				ServerSelectionTimeoutMS: 30000,
				SocketTimeoutMS:          30000,
				BulkRequestTimeoutMS:     30000,
			},
			ShardKeys: []string{"customer.id"},
		},
		Dcp: dcpConfig.Dcp{
			Username:   "user",
			Password:   "pass",
			BucketName: "bucketName",
			Hosts:      []string{"http://localhost:8091"},
			Dcp: dcpConfig.ExternalDcp{
				Group: dcpConfig.DCPGroup{
					Name: "groupName",
				},
			},
			Metadata: dcpConfig.Metadata{
				Config: map[string]string{
					"bucket":     "checkpoint-bucket-name",
					"scope":      "_default",
					"collection": "_default",
				},
				Type: "couchbase",
			},
		},
	}).Build()
	if err != nil {
		panic(err)
	}

	defer connector.Close()
	connector.Start()
}
