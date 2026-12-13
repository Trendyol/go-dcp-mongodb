# Examples

This directory contains examples demonstrating how to use `go-dcp-mongodb`.

## Prerequisites

- Go 1.26 or higher
- Docker and Docker Compose (for containerized setups)
- Access to Couchbase and MongoDB instances

## Examples Overview

1. **Default Mapper (`default-mapper/`)** — Minimal configuration using `DefaultMapper`.
2. **Simple (`simple/`)** — Custom `SetMapper` transforming Couchbase documents into MongoDB models.
3. **Simple Logger (`simple-logger/`)** — Custom `log/slog` logger via `SetLogger`.
4. **Struct Config (`struct-config/`)** — Programmatic Go struct configuration instead of YAML.
5. **Multi Collection (`multi-collection/`)** — Routing multiple Couchbase collections to separate MongoDB collections via `collectionMapping`.
6. **Grafana (`grafana/`)** — End-to-end monitoring stack with Prometheus and Grafana (`cd example/grafana && docker compose up --build`).

## Running an Example

```bash
cd example/simple
go run main.go
```

Or via Docker from the repository root:

```bash
docker build -f example/simple/Dockerfile -t go-dcp-mongodb-simple .
docker run --rm --network host go-dcp-mongodb-simple
```
