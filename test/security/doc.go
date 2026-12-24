// Package security holds the tests of the security checklist that need a whole daemon: no
// path of a request gets out of its folder, and no secret gets into a log or into any other
// place that is not meant to hold it. The tests have the integration build tag.
//
// Both tests read their cases from a source that cannot fall behind unnoticed. The path
// test takes the methods and their string fields from the schema, so a new method with a
// field that no case covers fails it. The leak test holds one table of the places each kind
// of secret may be in; every other place is searched and must not hold it.
//
// A failing case is a finding: it is reported, and neither the case nor the code is changed
// to make it pass.
package security
