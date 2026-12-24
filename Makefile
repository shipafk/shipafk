GENERATED = internal/brand/brand_gen.go LICENSE CLA.md install/install.sh install/install.ps1 README.md internal/rpc/permissions_gen.go

.PHONY: product rename check gate

# Regenerate the brand outputs and the permission table, then fail if they differ from the committed files.
product:
	go run ./product/gen -repo core -out .
	go run ./protocol/cmd/rpcgen -out internal/rpc/permissions_gen.go
	git diff --exit-code -- $(GENERATED)

# Set the Go module path from product.json, then regenerate the brand outputs; commit the result.
rename:
	go run ./product/gen -rename
	go run ./product/gen -repo core -out .

check:
	go run ./product/check

gate:
	$(MAKE) product
	test -z "$$(gofmt -l .)"
	go vet ./...
	go build ./...
	go tool staticcheck ./...
	go test -race -count=1 ./... -json | go run ./tools/noskip
	go test -race -count=1 -tags=integration ./test/...
	go test -count=1 -run TestF14_NormalizeLargeOutputIsFast -json ./internal/agent/claudecode | go run ./tools/noskip
	go test -count=1 -run TestF14_MaskLargeOutputIsFast -json ./internal/redact | go run ./tools/noskip
	go run ./protocol/cmd/vectors --verify
	go run ./protocol/cmd/schema --check-fixtures
	go tool govulncheck ./...
	go run ./product/check
	for os in linux darwin windows; do for arch in amd64 arm64; do GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -o /dev/null ./cmd/... || exit 1; done; done
	! git grep -nwE 'TO''DO|FIX''ME|XX''X|HA''CK' -- . ':!docs/' ':!*.md'
