// Package ci checks the GitHub workflow files under .github/workflows for syntax and for
// the repository's CI rules (S64). The checks live in the package tests; they read the
// files only and need no network.
package ci
