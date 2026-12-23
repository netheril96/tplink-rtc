BINARY := tplink-rtc

.PHONY: build test lint clean

build:
	CGO_ENABLED=1 go build -o $(BINARY) ./cmd/tplink-rtc

test:
	CGO_ENABLED=1 go test -race -count=1 ./...

lint:
	CGO_ENABLED=1 go vet ./...

clean:
	rm -f $(BINARY)
