.PHONY: build test test-sdk test-system test-db lint fmt check
export LF_TEST_DATABASE_URL ?= postgres://postgres:lf@127.0.0.1:55499/postgres?sslmode=disable
export LF_TEST_REQUIRED ?= 1

build:
	CGO_ENABLED=0 go build -trimpath -o bin/ledgerforge ./cmd/ledgerforge

fmt:
	gofmt -w api cmd internal sdk test

lint:
	test -z "$$(gofmt -l api cmd internal sdk test)"
	go vet ./...

test:
	go test -race -count=1 ./...

# Needs Node 20 or later and Python 3.11 or later.
test-sdk:
	cd sdk/go && go vet ./... && go test -race -count=1 ./...
	cd sdk/typescript && npm install --no-audit --no-fund --silent && npm test
	cd sdk/python && PYTHONPATH=src python3 -m unittest discover -s tests

# The real binary under load, with crashes.
test-system: build
	LF_SYSTEM_BINARY=$(CURDIR)/bin/ledgerforge go test -race -count=1 ./test/system

check: lint test test-sdk build

# A disposable in-memory database for tests. Never point tests at a real database.
test-db:
	docker start lfv2-pg || docker run -d --name lfv2-pg -e POSTGRES_PASSWORD=lf \
	  -p 127.0.0.1:55499:5432 --tmpfs /var/lib/postgresql:rw,size=6g \
	  postgres:18-alpine -c fsync=off -c max_connections=600
