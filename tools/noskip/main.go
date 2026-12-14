// Command noskip reads the JSON stream of `go test -json` on stdin, prints the test output
// as `go test` would, one package after the other, and exits 1 when a test was skipped
// (SPEC 9 allows none), when a test or package failed (a pipe hides the exit status of
// go test in a shell without pipefail), or when no test passed.
//
//	go test -race -count=1 -json ./... | go run ./tools/noskip
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
)

type event struct{ Action, Package, Test, Output string }

func main() { os.Exit(run(os.Stdin, os.Stdout, os.Stderr)) }

func run(in io.Reader, out, diag io.Writer) int {
	var skipped, failed []string
	passed := 0
	pending := map[string]*bytes.Buffer{} // output not printed yet, by package
	flush := func(pkg string) {
		if b := pending[pkg]; b != nil {
			out.Write(b.Bytes())
			delete(pending, pkg)
		}
	}
	r := bufio.NewReader(in)
	for {
		line, err := r.ReadBytes('\n')
		var e event
		switch {
		case len(line) == 0:
		case json.Unmarshal(line, &e) != nil || e.Action == "":
			out.Write(line) // not an event: pass it through
		default:
			name := e.Package
			if e.Test != "" {
				name += "." + e.Test
			}
			switch e.Action {
			case "output":
				if pending[e.Package] == nil {
					pending[e.Package] = &bytes.Buffer{}
				}
				pending[e.Package].WriteString(e.Output)
			case "skip": // a package without test files is reported as a package-level skip
				if e.Test != "" {
					skipped = append(skipped, name)
				}
			case "fail":
				failed = append(failed, name)
			case "pass":
				if e.Test != "" {
					passed++
				}
			}
			if e.Test == "" && e.Action != "output" && e.Action != "run" && e.Action != "start" {
				flush(e.Package)
			}
		}
		if err != nil {
			if err != io.EOF {
				fmt.Fprintln(diag, "noskip: reading the test stream:", err)
				failed = append(failed, "(stream)")
			}
			break
		}
	}
	pkgs := make([]string, 0, len(pending))
	for p := range pending {
		pkgs = append(pkgs, p)
	}
	slices.Sort(pkgs)
	for _, p := range pkgs {
		flush(p)
	}
	code := 0
	if len(skipped) > 0 {
		fmt.Fprintf(diag, "noskip: %d skipped test(s), SPEC 9 allows none:\n  %v\n", len(skipped), skipped)
		code = 1
	}
	if len(failed) > 0 {
		fmt.Fprintf(diag, "noskip: %d failure(s):\n  %v\n", len(failed), failed)
		code = 1
	}
	if passed == 0 && code == 0 {
		fmt.Fprintln(diag, "noskip: no test ran")
		code = 1
	}
	return code
}
