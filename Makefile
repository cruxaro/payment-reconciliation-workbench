.PHONY: configure up build test race vet checks e2e bench doctor
configure:
	@sh deploy/configure.sh

up: configure
	docker compose up --build

build:
	cd web && npm ci --no-audit --no-fund && npm run build
	mkdir -p bin
	go build -trimpath -o bin/reconcile ./cmd/reconcile

test:
	go test ./cmd/... ./internal/... ./migrations/...

race:
	go test -race ./cmd/... ./internal/... ./migrations/...

vet:
	go vet ./cmd/... ./internal/... ./migrations/...

checks: test vet
	@unformatted=$$(gofmt -l cmd internal migrations) && test -z "$$unformatted"
	cd web && npm run check && npm run lint

e2e:
	cd web && npm test

bench:
	go test ./internal/... -run '^$$' -bench . -benchmem

doctor:
	go run ./cmd/reconcile doctor
