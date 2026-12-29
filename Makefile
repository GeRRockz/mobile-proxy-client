# Kagi VPN — единая точка входа сборки, тестов и быстрых команд RepoMap.

export GOPATH ?= $(HOME)/gopath
export PATH := $(HOME)/go/bin:$(PATH)

GO ?= $(HOME)/go/bin/go
REPOMAP ?= $(shell command -v repomap 2>/dev/null || echo $(HOME)/.local/bin/repomap)
TOKENS ?= 1200
QUERY ?=

.DEFAULT_GOAL := help

.PHONY: help test test-go test-swift build build-core-ios build-core-android build-ios map context impact impact-tests go-tests-plan agent-score

help:
	@echo 'Цели:'
	@echo '  make test               — Go-тесты ядра + Swift-тест парсера (~2 мин)'
	@echo '  make test-go            — cd core && go test ./...'
	@echo '  make test-swift         — Linux-тест Swift-парсера подписок (~2 с)'
	@echo '  make build              — алиас на build-ios'
	@echo '  make build-core-ios     — XCFramework Go-ядра (core/scripts/build-ios.sh)'
	@echo '  make build-core-android — Android-ядро (core/scripts/build-android.sh)'
	@echo '  make build-ios          — ядро + копирование XCFramework + xtool dev build --ipa + patch-ipa.sh'
	@echo '  make map                — карта кода (repomap map . --tokens TOKENS)'
	@echo '  make context QUERY="..." — контекст под задачу (repomap context --query)'
	@echo '  make impact             — что затронула правка (repomap impact --changed)'
	@echo '  make impact-tests       — затронутые тесты (impact --changed --tests-only)'
	@echo '  make go-tests-plan      — план Go-тестов (repomap impact --go-tests -C core)'
	@echo '  make agent-score        — оценка качества карты (repomap score .)'

test: test-go test-swift

test-go:
	cd core && $(GO) test ./...

test-swift:
	./apps/ios/scripts/test-s3-import.sh

build: build-ios

build-core-ios:
	./core/scripts/build-ios.sh

build-core-android:
	./core/scripts/build-android.sh

# patch-ipa.sh удаляет исходный apps/ios/xtool/NETest.ipa и пишет apps/ios/xtool/NETest-<дата>.ipa
build-ios: build-core-ios
	rm -rf apps/ios/Frameworks/TunnelCore.xcframework
	mkdir -p apps/ios/Frameworks
	cp -R build/ios/TunnelCore.xcframework apps/ios/Frameworks/
	cd apps/ios && xtool dev build --ipa
	cd apps/ios && ./scripts/patch-ipa.sh xtool/NETest.ipa

map:
	$(REPOMAP) map . --tokens $(TOKENS)

context:
	@if [ -z "$(QUERY)" ]; then \
		echo 'Использование: make context QUERY="что искать" [TOKENS=1200]' >&2; exit 2; \
	fi
	$(REPOMAP) context --query "$(QUERY)" --tokens $(TOKENS)

impact:
	$(REPOMAP) impact --changed

impact-tests:
	$(REPOMAP) impact --changed --tests-only

go-tests-plan:
	$(REPOMAP) impact --go-tests -C core

agent-score:
	$(REPOMAP) score .
