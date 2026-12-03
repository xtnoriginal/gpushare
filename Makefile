.PHONY: build test fmt clean

build:
	go build -o bin/ ./cmd/...

test:
	go vet ./...
	go test ./...

fmt:
	gofmt -w .

clean:
	rm -rf bin state.json state.json.tmp *-credentials.json
