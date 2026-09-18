.PHONY: fmt vet test generate build run-api
fmt:
	gofmt -w $$(find . -name '*.go')
vet:
	go vet ./...
test:
	go test ./...
generate:
	sqlc generate
build:
	go build -o bin/api ./cmd/api
run-api:
	go run ./cmd/api
run-api-custom:
	HTTP_PORT=$${HTTP_PORT:-8080} HTTP_ADDR=$${HTTP_ADDR:-:$$HTTP_PORT} go run ./cmd/api

