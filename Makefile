# regpanel — основные цели разработки.
GO       ?= go
BIN      ?= tmp/regpanel
# Версия — из ближайшего semver-тега vX.Y.Z: на теге даёт ровно vX.Y.Z,
# после тега — vX.Y.Z-N-g<sha> (pre-release semver), при dirty — суффикс -dirty.
VERSION  ?= $(shell git describe --tags --dirty --match 'v*.*.*' 2>/dev/null || echo v0.0.0)
COMMIT   ?= $(shell git rev-parse --short HEAD 2>/dev/null)
DATE     ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
PKG      := github.com/alekseybb197/regpanel/internal/version
LDFLAGS  := -s -w -X $(PKG).Version=$(VERSION) -X $(PKG).Commit=$(COMMIT) -X $(PKG).Date=$(DATE)

.PHONY: build test cover lint fmt e2e e2e-keep run docker snapshot clean

build: ## собрать бинарь в tmp/
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN) ./cmd/regpanel

test: ## юнит-тесты с race detector
	$(GO) test -race -count=1 ./...

cover: ## покрытие
	$(GO) test -count=1 -coverprofile=tmp/coverage.out ./...
	$(GO) tool cover -func=tmp/coverage.out | tail -n 1

lint: ## gofmt + vet + staticcheck
	@test -z "$$(gofmt -l . | tee /dev/stderr)"
	$(GO) vet ./... && $(GO) vet -tags e2e ./...
	$(GO) run honnef.co/go/tools/cmd/staticcheck@2025.1.1 ./...

fmt:
	gofmt -w cmd internal test

e2e: ## стенд в docker compose + стендовые тесты
	test/stand/run.sh

e2e-keep: ## то же, но стенд остаётся работать
	KEEP=1 test/stand/run.sh

run: build ## запустить с примером конфигурации
	$(BIN) -c examples/regpanel.yaml serve

docker: ## собрать образ
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) -t regpanel:$(VERSION) .

snapshot: ## локальная сборка релиза без публикации
	goreleaser release --snapshot --clean

clean:
	rm -rf dist tmp/regpanel tmp/coverage.out
