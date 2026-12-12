// Package test holds the repository-level checks that run under the integration build
// tag (SPEC 9: go test -race -count=1 -tags=integration ./test/...). Without the tag
// the package has no tests, so the plain ./... run skips it.
package test
