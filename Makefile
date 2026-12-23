SHELL := bash

GOFLAGS ?=
FUZZTIME ?= 30s
ARC_TRACES ?=

test:
	go test -count=1 -cover -race ./...
	CACHE_TEST_ENGINE=direct go test -count=1 -race ./...
	CACHE_TEST_ENGINE=concurrent go test -count=1 -race ./...

lint:
	golangci-lint run ./...

fuzz:
	go test -run=NONE -fuzz=FuzzTableAgainstReference -fuzztime=$(FUZZTIME) ./internal/table/
	go test -run=NONE -fuzz=FuzzLRUAgainstModel -fuzztime=$(FUZZTIME) ./internal/policy/lru/
	go test -run=NONE -fuzz=FuzzLFUAgainstModel -fuzztime=$(FUZZTIME) ./internal/policy/lfu/
	go test -run=NONE -fuzz=FuzzS3FIFOAgainstModel -fuzztime=$(FUZZTIME) ./internal/policy/s3fifo/
	go test -run=NONE -fuzz=FuzzTinyLFUAgainstModel -fuzztime=$(FUZZTIME) ./internal/policy/tinylfu/

# Each target runs with and without the race detector: it sees unsynchronized accesses that happen to do no harm, but
# slows goroutines enough to hide the narrowest interleavings.
#
# Minimizing is off: coverage varies with scheduling, so the fuzzer would spend nearly all its time minimizing inputs.
fuzz-concurrent:
	for race in "" -race; do \
		go test $$race -run=NONE -fuzz=FuzzTableConcurrent -fuzztime=$(FUZZTIME) -fuzzminimizetime=1x ./internal/table/ && \
		go test $$race -run=NONE -fuzz=FuzzConcurrentDelivery -fuzztime=$(FUZZTIME) -fuzzminimizetime=1x ./internal/writebuf/ && \
		go test $$race -run=NONE -fuzz=FuzzEngineConcurrent -fuzztime=$(FUZZTIME) -fuzzminimizetime=1x ./internal/core/ && \
		go test $$race -run=NONE -fuzz=FuzzGetOrLoadCoherence -fuzztime=$(FUZZTIME) -fuzzminimizetime=1x . || exit 1; \
	done

bench:
	set -o pipefail; cd benchmarks && go test -run=NONE -bench=. -benchmem -cpu=1,2,4,8,16 -count=3 -timeout=120m . | tee bench.txt
	cd benchmarks && REPORT=bench.txt go test -run=TestReport -v .

hitratio:
	cd benchmarks && HITRATIO=1 ARC_TRACES=$(ARC_TRACES) go test -run=TestHitRatio -v -timeout=60m .

.PHONY: test lint fuzz fuzz-concurrent bench hitratio
