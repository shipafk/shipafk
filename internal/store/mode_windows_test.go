//go:build windows

package store_test

import "testing"

// assertOwnerOnly does nothing on Windows: file modes do not exist there, and SPEC 5.1
// and 8.3 define no ACL for the database file.
func assertOwnerOnly(t *testing.T, path string) { t.Helper() }
