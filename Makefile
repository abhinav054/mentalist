.PHONY: test integration offline-test bench build fmt vet
build:
	go build ./cmd/mentalist ./cmd/mentalist-admin ./examples/agent
test:
	go test -race ./...
integration:
	@test -n "$(TEST_DATABASE_URL)" || (echo 'Set TEST_DATABASE_URL to a test PostgreSQL administrator URL'; exit 1)
	go test -race ./internal/store -run TestPostgresLifecycle -v
offline-test:
	@test -n "$(EMBEDDING_TEST_CONFIG)" || (echo 'Set EMBEDDING_TEST_CONFIG to an embedding config JSON'; exit 1)
	go test -race ./internal/embedding -run TestOfflineONNX -v
bench:
	go test ./internal/memory ./internal/embedding ./internal/store -run '^$$' -bench . -benchmem
fmt:
	gofmt -w cmd internal memory embedding sdk examples migrations
vet:
	go vet ./...
