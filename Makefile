.PHONY: fmt vet test generate build run-api run-worker
fmt:
	gofmt -w $$(find . -name '*.go')
vet:
	go vet ./...
test:
	go test ./...
generate:
	sqlc generate
build:
	go build ./cmd/api
	go build ./cmd/judge-worker
run-api:
	go run ./cmd/api
run-worker:
	go run ./cmd/judge-worker
