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
	go build -o bin/api ./cmd/api
	go build -o bin/judge-worker ./cmd/judge-worker
run-api:
	go run ./cmd/api
run-worker:
	go run ./cmd/judge-worker
run-api-custom:
	HTTP_PORT=$${HTTP_PORT:-8080} HTTP_ADDR=$${HTTP_ADDR:-:$$HTTP_PORT} go run ./cmd/api
run-worker-custom:
	JUDGE_PORT=$${JUDGE_PORT:-9090} JUDGE_ADDR=$${JUDGE_ADDR:-:$$JUDGE_PORT} go run ./cmd/judge-worker
