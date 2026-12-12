VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)
PG ?= postgres://ofci:ofci@localhost:5432/ofci?sslmode=disable

.PHONY: run test test-pg lint build image up demo dashboard
run:            ## API + banco simulado em memória, sem dependências
	LOG_FORMAT=text go run ./cmd/ofci serve
test:           ## testes unitários e ponta a ponta (memória)
	go test -race -count=1 ./...
test-pg:        ## os mesmos testes sobre Postgres (make up antes)
	OFCI_TEST_DATABASE_URL='$(PG)' go test -race -count=1 ./...
lint:
	gofmt -l . | (! grep .) && go vet ./...
build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/ofci ./cmd/ofci
image:
	docker build --build-arg VERSION=$(VERSION) -t ofci-go:$(VERSION) .
up:
	docker compose up --build
demo:
	./scripts/demo.sh
dashboard:      ## regera deploy/grafana/ofci-investments-go.json
	python3 deploy/grafana/generate_dashboard.py
