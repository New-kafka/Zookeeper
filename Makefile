GO_VARS := CGO_ENABLED=0 GOOS=linux GOARCH=amd64

.PHONY: resolve vet test test-race build run clean

resolve:
	@echo "Resolving dependencies..."
	go mod tidy

vet:
	go vet ./...

# Unit tests always run. Database-backed tests run only when TEST_DATABASE_URL is set.
test:
	go test ./...

test-race:
	go test -race ./...

build:
	@echo "Building..."
	$(GO_VARS) go build -o ./bin/zookeeper ./cmd

run: build
	./bin/zookeeper

clean:
	rm -rf ./bin
