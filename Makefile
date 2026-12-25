.PHONY: help tidy fmt vet test test-integration build run demo demo-image compose-up compose-down compose-reset psql

help:
	@echo "make tidy              download deps and tidy go.mod/go.sum"
	@echo "make fmt               format all Go files"
	@echo "make vet               run go vet"
	@echo "make test              unit tests (no database needed)"
	@echo "make test-integration  all tests incl. PostgreSQL tests (needs ORBIT_TEST_DATABASE_URL)"
	@echo "make build             build bin/orbit-core"
	@echo "make run               run Core locally (loads .env if present; see .env.example)"
	@echo "make demo              run the demo composition locally (cmd/orbit-demo)"
	@echo "make demo-image        build the demo container image orbit-demo"
	@echo "make compose-up        start local PostgreSQL"
	@echo "make compose-down      stop local PostgreSQL (keeps data)"
	@echo "make compose-reset     stop local PostgreSQL and delete its data"
	@echo "make psql              open psql against local PostgreSQL"

tidy:
	go mod tidy

fmt:
	gofmt -w .

vet:
	go vet ./...

test:
	go test ./...

test-integration:
	go test -count=1 ./...

build:
	go build -trimpath -ldflags "-X main.version=dev -X main.commit=$$(git rev-parse --short HEAD)" -o bin/orbit-core.exe ./cmd/core

run:
	go run ./cmd/core

demo:
	go run ./cmd/orbit-demo

demo-image:
	docker build -f deploy/demo/Dockerfile -t orbit-demo .

compose-up:
	docker compose -f deploy/compose.yaml up -d --wait

compose-down:
	docker compose -f deploy/compose.yaml down

compose-reset:
	docker compose -f deploy/compose.yaml down -v

psql:
	docker compose -f deploy/compose.yaml exec postgres psql -U orbit -d orbit
