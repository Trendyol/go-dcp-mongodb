package main

import (
	"os"

	dcpmongodb "github.com/Trendyol/go-dcp-mongodb"
	"github.com/rs/zerolog"
)

func main() {
	logger := createLogger()
	connector, err := dcpmongodb.NewConnectorBuilder("config.yml").
		SetLogger(logger).
		Build()
	if err != nil {
		panic(err)
	}

	defer connector.Close()
	connector.Start()
}

func createLogger() zerolog.Logger {
	zerolog.MessageFieldName = "msg"
	zerolog.LevelFieldName = "logLevel"
	zerolog.TimestampFieldName = "timestamp"

	return zerolog.New(os.Stdout).
		Level(zerolog.ErrorLevel).
		With().
		Timestamp().
		Logger()
}
