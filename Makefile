.PHONY: build test test-db lint fmt check
export LF_TEST_DATABASE_URL ?= postgres://postgres:lf@127.0.0.1:55499/postgres?sslmode=disable
export LF_TEST_REQUIRED ?= 1

build:
	CGO_ENABLED=0 go build -trimpath -o bin/ledgerforge ./cmd/ledgerforge

fmt:
	gofmt -w cmd internal

lint:
	test -z "$$(gofmt -l cmd internal)"
	go vet ./...

test:
	go test -race -count=1 ./...

check: lint test build

# A disposable in-memory database for tests. Never point tests at a real database.
test-db:
	docker start lfv2-pg || docker run -d --name lfv2-pg -e POSTGRES_PASSWORD=lf \
	  -p 127.0.0.1:55499:5432 --tmpfs /var/lib/postgresql:rw,size=6g \
	  postgres:18-alpine -c fsync=off -c max_connections=600
