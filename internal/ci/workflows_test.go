package ci

// S64 self-tests: the workflow files are checked for SYNTAX and policy only, because only
// the hosting service can run them. No YAML parser is a dependency (SPEC 3.3),
// so the checks are line based and rely on block style, which all workflows use. The
// product name, slug, organisation and module path are read from product/product.json at
// run time; no test writes them as literals.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// root is the core repo root: this package lives at internal/ci.
var root = func() string {
	p, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		panic(err)
	}
	return p
}()

var (
	sha40       = regexp.MustCompile(`^[0-9a-f]{40}$`)
	actionName  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(/[A-Za-z0-9_./-]+)?$`)
	versionNote = regexp.MustCompile(`^#\s*v\d+(\.\d+)*\S*$`)
	usesLine    = regexp.MustCompile(`^\s*(?:-\s+)?uses:\s+(\S+)(?:\s+(#.*))?\s*$`)
	jobKey      = regexp.MustCompile(`^  [A-Za-z0-9_-]+:\s*$`)
	timeoutKey  = regexp.MustCompile(`^    timeout-minutes:\s*\S+`)
	secretRef   = regexp.MustCompile(`secrets\.([A-Za-z0-9_]+)`)
	writeAll    = regexp.MustCompile(`permissions:\s*write-all`)
	inheritKey  = regexp.MustCompile(`^\s*secrets:\s*inherit`)
	plainName   = regexp.MustCompile(`^\s*(?:-\s+)?name:\s+[^"'\s].*:(\s|$)`)
)

// policy is what check enforces on one workflow file.
type policy struct {
	lits        []string // brand literals, lower case: name, slug, org, module path
	allowTarget bool     // the file may use the base-repository event pull_request_target
}

// code returns the line without a YAML comment.
func code(line string) string {
	if strings.HasPrefix(strings.TrimSpace(line), "#") {
		return ""
	}
	if i := strings.Index(line, " #"); i >= 0 {
		return line[:i]
	}
	return line
}

// check returns one problem per rule broken by the workflow text; none means it passes.
func check(text string, p policy) []string {
	var bad []string
	add := func(n int, format string, a ...any) {
		bad = append(bad, fmt.Sprintf("line %d: ", n)+fmt.Sprintf(format, a...))
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	lower := strings.ToLower(text)
	for i, l := range p.lits {
		if strings.Contains(lower, l) {
			bad = append(bad, fmt.Sprintf("brand literal %d of product.json found: use ${{ github.repository }}", i))
		}
	}
	lines := strings.Split(text, "\n")
	var hasPerm, hasOn, hasJobs bool
	jobsAt := -1
	for i, line := range lines {
		n := i + 1
		if indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]; strings.Contains(indent, "\t") {
			add(n, "tab in indentation (not valid YAML)")
		}
		c := code(line)
		switch {
		case strings.HasPrefix(line, "permissions:"):
			hasPerm = true
		case strings.HasPrefix(line, "on:") || strings.HasPrefix(line, `"on":`):
			hasOn = true
		case strings.HasPrefix(line, "jobs:"):
			hasJobs, jobsAt = true, i
		}
		if writeAll.MatchString(c) {
			add(n, "permissions: write-all")
		}
		if strings.Contains(c, "pull_request_target") && !p.allowTarget {
			add(n, "pull_request_target is not allowed in this workflow")
		}
		if p.allowTarget {
			if strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(c), "- "), "run:") || strings.Contains(c, "github.event.pull_request.head") {
				add(n, "a pull_request_target workflow must not run commands or touch the pull request head")
			}
		}
		for _, m := range secretRef.FindAllStringSubmatch(c, -1) {
			if m[1] != "GITHUB_TOKEN" {
				add(n, "secret %s: only the built-in GITHUB_TOKEN is allowed", m[1])
			}
		}
		if inheritKey.MatchString(c) {
			add(n, "secrets: inherit")
		}
		if plainName.MatchString(c) {
			add(n, "a name with a colon needs quotes (not valid YAML)")
		}
		if t := strings.TrimPrefix(strings.TrimSpace(c), "- "); strings.HasPrefix(t, "uses:") {
			m := usesLine.FindStringSubmatch(line)
			if m == nil {
				add(n, "uses: value is not a plain token")
				continue
			}
			checkUses(n, m[1], m[2], p, add)
		}
	}
	if !hasPerm {
		bad = append(bad, "no top-level permissions:")
	}
	if !hasOn {
		bad = append(bad, "no top-level on:")
	}
	if !hasJobs {
		bad = append(bad, "no top-level jobs:")
	} else {
		bad = append(bad, jobTimeouts(lines, jobsAt)...)
	}
	return bad
}

// checkUses applies the pinning rule to one uses: value and its trailing comment.
func checkUses(n int, v, comment string, p policy, add func(int, string, ...any)) {
	if strings.HasPrefix(v, "./") {
		return // a local action lives in this repository
	}
	name, ref, ok := strings.Cut(v, "@")
	switch {
	case !ok || !actionName.MatchString(name):
		add(n, "uses: %q is not <owner>/<repo>@<sha>", v)
	case !sha40.MatchString(ref):
		add(n, "uses: %q is not pinned by a full 40-hex commit SHA", v)
	case !versionNote.MatchString(comment):
		add(n, "uses: %q has no trailing version comment like '# v1.2.3'", v)
	case p.allowTarget && strings.HasPrefix(name, "actions/checkout"):
		add(n, "a pull_request_target workflow must not check out code")
	}
}

// jobTimeouts reports every job under the jobs: line at jobsAt without timeout-minutes.
func jobTimeouts(lines []string, jobsAt int) []string {
	var bad []string
	type job struct {
		line   int
		timeIt bool
	}
	var jobs []job
	for i := jobsAt + 1; i < len(lines); i++ {
		l := lines[i]
		if l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#") {
			break // the next top-level key
		}
		if jobKey.MatchString(l) {
			jobs = append(jobs, job{line: i + 1})
		} else if timeoutKey.MatchString(l) && len(jobs) > 0 {
			jobs[len(jobs)-1].timeIt = true
		}
	}
	if len(jobs) == 0 {
		return []string{"jobs: has no job"}
	}
	for _, j := range jobs {
		if !j.timeIt {
			bad = append(bad, fmt.Sprintf("line %d: job has no timeout-minutes", j.line))
		}
	}
	return bad
}

// literals reads the strings no workflow may hold from product/product.json: name, slug,
// identifiers.github_org and identifiers.go_module, lower case, nulls skipped.
func literals(t *testing.T) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, "product", "product.json"))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Name        string `json:"name"`
		Slug        string `json:"slug"`
		Identifiers struct {
			GitHubOrg *string `json:"github_org"`
			GoModule  *string `json:"go_module"`
		} `json:"identifiers"`
	}
	if err := json.Unmarshal(data, &p); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range []string{p.Name, p.Slug, deref(p.Identifiers.GitHubOrg), deref(p.Identifiers.GoModule)} {
		if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	if len(out) < 2 {
		t.Fatalf("product.json yields %d brand literals, want name and slug at least", len(out))
	}
	return out
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func readWorkflow(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".github", "workflows", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

// trimmed returns the trimmed non-comment lines of a workflow, with a leading "- " and a
// one-line "run: " removed so that a command reads the same in both step forms.
func trimmed(text string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		c := strings.TrimSpace(code(l))
		c = strings.TrimPrefix(strings.TrimPrefix(c, "- "), "run: ")
		if c != "" {
			out = append(out, c)
		}
	}
	return out
}

const pinned = "actions/checkout@0123456789abcdef0123456789abcdef01234567 # v1.2.3"

// good is the smallest workflow that passes check.
var good = strings.Join([]string{
	"name: t",
	"on:",
	"  push:",
	"permissions:",
	"  contents: read",
	"jobs:",
	"  a:",
	"    runs-on: ubuntu-latest",
	"    timeout-minutes: 5",
	"    steps:",
	"      - uses: " + pinned,
	"",
}, "\n")

func TestF05_B_checkAcceptsAMinimalPinnedWorkflow(t *testing.T) {
	if bad := check(good, policy{lits: literals(t)}); len(bad) != 0 {
		t.Fatalf("minimal workflow rejected: %v", bad)
	}
}

func TestF05_B_checkRejectsEachBrokenRule(t *testing.T) {
	lits := literals(t)
	sha := "0123456789abcdef0123456789abcdef01234567"
	cases := []struct {
		name string
		text string
		pol  policy
		want string
	}{
		{"unpinned tag", strings.Replace(good, "@"+sha, "@v4", 1), policy{}, "40-hex"},
		{"short sha", strings.Replace(good, "@"+sha, "@"+sha[:39], 1), policy{}, "40-hex"},
		{"upper-case sha", strings.Replace(good, "@"+sha, "@"+strings.ToUpper(sha), 1), policy{}, "40-hex"},
		{"branch ref", strings.Replace(good, "@"+sha, "@main", 1), policy{}, "40-hex"},
		{"no ref", strings.Replace(good, "@"+sha, "", 1), policy{}, "<owner>/<repo>@<sha>"},
		{"no version comment", strings.Replace(good, " # v1.2.3", "", 1), policy{}, "version comment"},
		{"docker image", strings.Replace(good, pinned, "docker://alpine@sha256:"+strings.Repeat("a", 64), 1), policy{}, "docker://"},
		{"pull_request_target", strings.Replace(good, "  push:", "  pull_request_target:", 1), policy{}, "pull_request_target"},
		{"missing permissions", strings.Replace(good, "permissions:\n  contents: read\n", "", 1), policy{}, "no top-level permissions"},
		{"indented permissions only", strings.Replace(good, "permissions:\n  contents: read\n", "    permissions:\n      contents: read\n", 1), policy{}, "no top-level permissions"},
		{"write-all", strings.Replace(good, "  contents: read", "  write-all", 1) + "    permissions: write-all\n", policy{}, "write-all"},
		{"other secret", good + "      - run: echo ${{ secrets.DEPLOY_KEY }}\n", policy{}, "DEPLOY_KEY"},
		{"secrets inherit", good + "    secrets: inherit\n", policy{}, "secrets: inherit"},
		{"no timeout", strings.Replace(good, "    timeout-minutes: 5\n", "", 1), policy{}, "timeout-minutes"},
		{"tab indent", strings.Replace(good, "  push:", "\tpush:", 1), policy{}, "tab"},
		{"unquoted colon in a name", good + "      - name: a (b: c)\n        run: id\n", policy{}, "needs quotes"},
		{"no jobs", "name: t\non:\n  push:\npermissions:\n  contents: read\n", policy{}, "jobs"},
		{"name literal", good + "# " + lits[0] + "\n", policy{lits: lits}, "brand literal"},
		{"slug literal", good + "      - run: echo " + strings.ToUpper(lits[1]) + "\n", policy{lits: lits}, "brand literal"},
		{"checkout in target workflow", strings.Replace(good, "  push:", "  pull_request_target:", 1), policy{allowTarget: true}, "check out"},
		{"run in target workflow", strings.Replace(good, "  push:", "  pull_request_target:", 1) + "      - run: id\n", policy{allowTarget: true}, "must not run"},
		{"pr head in target workflow", good + "      - uses: ./x\n        with:\n          ref: ${{ github.event.pull_request.head.sha }}\n", policy{allowTarget: true}, "pull request head"},
	}
	for _, c := range cases {
		bad := check(c.text, c.pol)
		if !slices.ContainsFunc(bad, func(s string) bool { return strings.Contains(s, c.want) }) {
			t.Errorf("%s: want a problem containing %q, got %v", c.name, c.want, bad)
		}
	}
}

func TestF05_B_checkAllowsLocalActionsAndTheBuiltInTokenOnly(t *testing.T) {
	text := good + "      - uses: ./.github/actions/x\n      - run: echo ${{ secrets.GITHUB_TOKEN }}\n"
	if bad := check(text, policy{lits: literals(t)}); len(bad) != 0 {
		t.Fatalf("rejected: %v", bad)
	}
	target := strings.Replace(good, "  push:", "  pull_request_target:", 1)
	target = strings.Replace(target, "      - uses: "+pinned, "      - uses: owner/repo@0123456789abcdef0123456789abcdef01234567 # v1.2.3", 1)
	if bad := check(target, policy{allowTarget: true}); len(bad) != 0 {
		t.Fatalf("a pull_request_target workflow with one pinned action and no checkout was rejected: %v", bad)
	}
}

// Every workflow file of the repository passes the rules above. Only cla.yml may use
// pull_request_target: the CLA action must run in the base repository to comment on pull
// requests from forks and to write the signatures; it checks nothing out and runs no shell.
func TestF05_B_everyWorkflowFilePassesSyntaxAndPolicyChecks(t *testing.T) {
	lits := literals(t)
	dir := filepath.Join(root, ".github", "workflows")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
		if ext := filepath.Ext(e.Name()); ext != ".yml" {
			t.Errorf("%s: workflow files use the .yml extension", e.Name())
			continue
		}
		bad := check(readWorkflow(t, e.Name()), policy{lits: lits, allowTarget: e.Name() == "cla.yml"})
		for _, b := range bad {
			t.Errorf("%s: %s", e.Name(), b)
		}
	}
	for _, want := range []string{"ci.yml", "cla.yml", "release.yml"} {
		if !slices.Contains(names, want) {
			t.Errorf("%s is missing from .github/workflows (have %v)", want, names)
		}
	}
}

// spec9 are the SPEC 9 core lines the CI runs directly, in the form the Makefile gate
// uses them. Left out: the -tags=agent line (it needs a signed-in agent, which a hosted
// runner does not have) and product/check --release (M8).
var spec9 = []string{
	"go run ./product/gen -repo core -out .",
	"go run ./protocol/cmd/rpcgen -out internal/rpc/permissions_gen.go",
	`test -z "$(gofmt -l .)"`,
	"go vet ./...",
	"go build ./...",
	"go tool staticcheck ./...",
	"go test -race -count=1 ./...",
	"go test -race -count=1 -tags=integration ./test/...",
	"go run ./protocol/cmd/vectors --verify",
	"go run ./protocol/cmd/schema --check-fixtures",
	"go tool govulncheck ./...",
	"go run ./product/check",
	"for os in linux darwin windows; do for arch in amd64 arm64; do GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -o /dev/null ./cmd/... || exit 1; done; done",
	`! git grep -nwE 'TO''DO|FIX''ME|XX''X|HA''CK' -- . ':!docs/' ':!*.md'`,
}

func TestF05_B_ciRunsSpec9GoLinesDirectlyOnThreeOperatingSystems(t *testing.T) {
	text := readWorkflow(t, "ci.yml")
	lines := trimmed(text)
	for _, want := range spec9 {
		if !slices.Contains(lines, want) {
			t.Errorf("ci.yml lacks the SPEC 9 line %q", want)
		}
	}
	for _, os := range []string{"ubuntu-latest", "macos-latest", "windows-latest"} {
		if !slices.Contains(lines, "os: "+os) {
			t.Errorf("ci.yml matrix lacks the %s runner", os)
		}
	}
	for _, want := range []string{
		"runs-on: ${{ matrix.os }}",
		"fail-fast: false",
		"shell: bash", // the gate is POSIX shell: Git Bash on the Windows runner
		"submodules: recursive",
		"go-version-file: go.mod",
		"cancel-in-progress: true",
		`CGO_ENABLED: "1"`, // go test -race needs cgo
		"git diff --exit-code -- $generated",
		`generated="$(sed -n 's/^GENERATED = //p' Makefile)"`,
		`sc="$(go tool -n staticcheck)"`, // built for the host, then run for the other two OS targets
		`GOOS="$other" CGO_ENABLED=0 "$sc" ./...`,
		"core.autocrlf false", // gofmt, goldens and the generated-file diff read bytes
	} {
		if !strings.Contains(strings.Join(lines, "\n"), want) {
			t.Errorf("ci.yml lacks %q", want)
		}
	}
	// Top-level least privilege and the git 2.40 gate.
	if !strings.Contains(text, "\npermissions:\n  contents: read\n") {
		t.Error("ci.yml top-level permissions must be exactly contents: read")
	}
	if !strings.Contains(text, `"$minor" -lt 40`) {
		t.Error("ci.yml has no step that fails on git older than 2.40")
	}
	for _, l := range lines {
		switch {
		case l == "make" || strings.HasPrefix(l, "make ") || strings.Contains(l, "$(MAKE)"):
			t.Errorf("ci.yml runs make (absent on Windows): %q", l)
		case strings.Contains(l, "-tags=agent"), strings.Contains(l, "--release"):
			t.Errorf("ci.yml carries an agent-tag or release-check line: %q", l)
		case strings.Contains(l, "GOTOOLCHAIN") && !strings.HasSuffix(l, "auto"):
			t.Errorf("ci.yml must allow toolchain download: %q", l)
		}
	}
}

// The workflow reads the list of generated files from the Makefile with sed instead of
// copying it, so the Makefile stays the only place that names them.
func TestF05_B_makefileGeneratedListCanBeReadByTheWorkflow(t *testing.T) {
	data, err := os.ReadFile(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^GENERATED = \S`).Match(data) {
		t.Fatal("Makefile has no single-line `GENERATED = <files>` for the workflow to read")
	}
}

func TestF05_B_claWorkflowUsesTheCLAActionWithSignaturesInThisRepository(t *testing.T) {
	text := readWorkflow(t, "cla.yml")
	lines := trimmed(text)
	has := func(prefix string) bool {
		return slices.ContainsFunc(lines, func(l string) bool { return strings.HasPrefix(l, prefix) })
	}
	for _, want := range []string{
		"uses: contributor-assistant/github-action@",
		"issue_comment:",
		"pull_request_target:",
		"path-to-signatures:",
		"path-to-document:",
		"branch:",
		"GITHUB_TOKEN: ${{ secrets.GITHUB_TOKEN }}",
	} {
		if !has(want) {
			t.Errorf("cla.yml lacks %q", want)
		}
	}
	// Signatures stay in this repository: no remote inputs and no personal access token.
	for _, l := range lines {
		for _, banned := range []string{"remote-organization-name", "remote-repository-name", "PERSONAL_ACCESS_TOKEN"} {
			if strings.Contains(l, banned) {
				t.Errorf("cla.yml must keep signatures in this repository: %q", l)
			}
		}
	}
	// Names come from the github context; the document is a file that exists in the repo.
	if !strings.Contains(text, "${{ github.repository }}") {
		t.Error("cla.yml does not build the document URL from github.repository")
	}
	m := regexp.MustCompile(`(?m)^\s+CLA_DOCUMENT_PATH:\s*(\S+)\s*$`).FindStringSubmatch(text)
	if m == nil {
		t.Fatal("cla.yml has no CLA_DOCUMENT_PATH")
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(m[1]))); err != nil {
		t.Errorf("CLA_DOCUMENT_PATH %q does not exist in the repository: %v", m[1], err)
	}
	// The header says what must exist first and that the check is not required.
	head := strings.ToLower(text[:strings.Index(text, "\nname:")])
	for _, want := range []string{"signatures branch", "must exist", "not a required check", "legal"} {
		if !strings.Contains(head, want) {
			t.Errorf("cla.yml header comment lacks %q", want)
		}
	}
	// The token is read-only by default; only the one job widens it.
	if !strings.Contains(text, "\npermissions:\n  contents: read\n") {
		t.Error("cla.yml top-level permissions must be exactly contents: read")
	}
}

// No workflow comment describes itself as switched off or the CLA as unfinished.
func TestF05_B_workflowsDoNotCallThemselvesDisabled(t *testing.T) {
	for _, name := range []string{"ci.yml", "cla.yml", "release.yml"} {
		text := strings.ToLower(readWorkflow(t, name))
		for _, stale := range []string{"not enabled", "no remote repository", "placeholder"} {
			if strings.Contains(text, stale) {
				t.Errorf("%s still says %q", name, stale)
			}
		}
	}
}

// jobBlock returns the lines of one job of a workflow, without comments.
func jobBlock(t *testing.T, text, name string) string {
	t.Helper()
	var out []string
	in := false
	for _, l := range strings.Split(text, "\n") {
		if jobKey.MatchString(l) || (l != "" && !strings.HasPrefix(l, " ") && !strings.HasPrefix(l, "#")) {
			in = l == "  "+name+":"
		}
		if in {
			out = append(out, code(l))
		}
	}
	if len(out) == 0 {
		t.Fatalf("no job %q", name)
	}
	return strings.Join(out, "\n")
}

// F-37: a tag gives a draft only, after the CI of the same commit and two builds that agree.
func TestF37_4_releaseWorkflowDraftsOnlyAfterCIAndTwoEqualBuilds(t *testing.T) {
	text := readWorkflow(t, "release.yml")
	all := strings.Join(trimmed(text), "\n")
	for _, want := range []string{
		`tags: ["v*"]`,
		"needs: [ci, build-first, build-second]",
		"go run ./product/check --release",
		`if [ "$FIRST_SUMS" != "$SECOND_SUMS" ]; then`,
		"gh release create",
		"--draft --verify-tag",
	} {
		if !strings.Contains(all, want) {
			t.Errorf("release.yml lacks %q", want)
		}
	}
	for _, banned := range []string{"secrets.", "--draft=false", "release sign", "always()", "continue-on-error", "upload-artifact"} {
		if strings.Contains(all, banned) {
			t.Errorf("release.yml holds %q", banned)
		}
	}
	ciJob := jobBlock(t, text, "ci")
	for _, want := range []string{"--workflow ci.yml", `--commit "$GITHUB_SHA"`, `"completed success"`, "exit 1"} {
		if !strings.Contains(ciJob, want) {
			t.Errorf("the ci job lacks %q", want)
		}
	}
	for _, job := range []string{"build-first", "build-second"} {
		block := jobBlock(t, text, job)
		for _, want := range []string{"go run ./tools/release build", "cache: false", "go-version-file: go.mod", "submodules: recursive"} {
			if !strings.Contains(block, want) {
				t.Errorf("%s lacks %q", job, want)
			}
		}
		if strings.Contains(block, "needs:") {
			t.Errorf("%s does not build on its own", job)
		}
	}
	// Least rights: read-only at the top, write in the draft job only.
	if !strings.Contains(text, "\npermissions:\n  contents: read\n") {
		t.Error("release.yml top-level permissions must be exactly contents: read")
	}
	if n := strings.Count(all, ": write"); n != 1 || !strings.Contains(jobBlock(t, text, "draft"), "contents: write") {
		t.Errorf("only the draft job may write, and only contents (%d write rights)", n)
	}
}

// The real release.yml, broken one way at a time, is refused.
func TestF05_B_releaseWorkflowStillRefusesUnpinnedActionWriteAllAndSecret(t *testing.T) {
	text := readWorkflow(t, "release.yml")
	pol := policy{lits: literals(t)}
	if bad := check(text, pol); len(bad) != 0 {
		t.Fatalf("release.yml rejected before any change: %v", bad)
	}
	for _, c := range []struct{ name, text, want string }{
		{"unpinned action", regexp.MustCompile(`@[0-9a-f]{40}`).ReplaceAllString(text, "@v7"), "40-hex"},
		{"write-all token", strings.Replace(text, "\npermissions:\n  contents: read\n", "\npermissions: write-all\n", 1), "write-all"},
		{"signing key as a secret", strings.Replace(text, "github.token", "secrets.RELEASE_KEY", 1), "RELEASE_KEY"},
		{"no timeout", strings.Replace(text, "    timeout-minutes: 90\n", "", 1), "timeout-minutes"},
	} {
		if c.text == text {
			t.Errorf("%s: the change did not apply to release.yml", c.name)
			continue
		}
		bad := check(c.text, pol)
		if !slices.ContainsFunc(bad, func(s string) bool { return strings.Contains(s, c.want) }) {
			t.Errorf("%s: want a problem containing %q, got %v", c.name, c.want, bad)
		}
	}
}

// The real cla.yml, broken one way at a time, is refused.
func TestF05_B_claWorkflowStillRefusesUnpinnedActionWriteTokenAndRunStep(t *testing.T) {
	text := readWorkflow(t, "cla.yml")
	pol := policy{lits: literals(t), allowTarget: true}
	if bad := check(text, pol); len(bad) != 0 {
		t.Fatalf("cla.yml rejected before any change: %v", bad)
	}
	for _, c := range []struct{ name, text, want string }{
		{"unpinned action", regexp.MustCompile(`@[0-9a-f]{40}`).ReplaceAllString(text, "@v2"), "40-hex"},
		{"write-all token", strings.Replace(text, "\npermissions:\n  contents: read\n", "\npermissions: write-all\n", 1), "write-all"},
		{"personal access token", strings.Replace(text, "secrets.GITHUB_TOKEN", "secrets.PERSONAL_ACCESS_TOKEN", 1), "PERSONAL_ACCESS_TOKEN"},
		{"run step", text + "      - run: id\n", "must not run"},
	} {
		if c.text == text {
			t.Errorf("%s: the change did not apply to cla.yml", c.name)
			continue
		}
		bad := check(c.text, pol)
		if !slices.ContainsFunc(bad, func(s string) bool { return strings.Contains(s, c.want) }) {
			t.Errorf("%s: want a problem containing %q, got %v", c.name, c.want, bad)
		}
	}
}
