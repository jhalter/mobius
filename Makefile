server:
	go build -ldflags "-X main.version=$$(git describe --exact-match --tags || echo "dev" ) -X main.commit=$$(git rev-parse --short HEAD)" -o mobius-hotline-server cmd/mobius-hotline-server/main.go

.PHONY: test
test:
	go test ./... -race -shuffle=on

.PHONY: cover
cover:
	go test ./... -race -shuffle=on -coverprofile=coverage.out -covermode=atomic
	go tool cover -html=coverage.out

.PHONY: lint
lint:
	golangci-lint run
