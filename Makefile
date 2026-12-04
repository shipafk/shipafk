GENERATED = internal/brand/brand_gen.go LICENSE CLA.md

.PHONY: product check gate

# Regenerate the brand outputs, then fail if they differ from the committed files.
product:
	go run ./product/gen -repo core -out .
	git diff --exit-code -- $(GENERATED)

check:
	go run ./product/check

gate:
	$(MAKE) product
	test -z "$$(gofmt -l .)"
	go vet ./...
	go build ./...
	go test -race -count=1 ./...
	go run ./product/check
	for os in linux darwin windows; do for arch in amd64 arm64; do GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -o /dev/null ./cmd/... || exit 1; done; done
	! git grep -nwE 'TO''DO|FIX''ME|XX''X|HA''CK' -- . ':!docs/' ':!*.md'
