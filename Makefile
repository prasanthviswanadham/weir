VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w \
  -X github.com/prasanthviswanadham/weir/internal/version.Version=$(VERSION) \
  -X github.com/prasanthviswanadham/weir/internal/version.Commit=$(COMMIT) \
  -X github.com/prasanthviswanadham/weir/internal/version.Date=$(DATE)

.PHONY: all build test vet lint fmt tidy image chart-lint clean

all: vet test build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/weir ./cmd/weir

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

lint:
	golangci-lint run

fmt:
	gofmt -s -w .

tidy:
	go mod tidy

image:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t weir:$(VERSION) .

chart-lint:
	helm lint deploy/helm/weir
	./hack/check-chart-rbac.sh

clean:
	rm -rf bin dist

.PHONY: e2e
e2e:
	./test/e2e/smoke.sh
