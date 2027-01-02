package brand_test

// F-01 acceptance tests for the core repo (slices C1 and C5). Criteria that need the
// apps, the website or the paddlesync tool (AC2, and the other repos' halves of AC1)
// are tested in those repos. AC4 (brand-literal check) runs through `make check`.
//
// The rename values and every brand fixture are built at run time: `make check`
// scans this file for the current name and slug, so neither may appear as a literal.

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// newName and newSlug are the rename target, split so no literal is in this file.
const newName = "Ze" + "phyr"

var newSlug = strings.ToLower(newName)

// ---- AC1: renaming flows through every core output ----

func TestF01_A1_renameFlowsThroughCoreOutputs(t *testing.T) {
	orig := loadProd(t, root)
	dir := newCopy(t)
	editProduct(t, dir, func(m map[string]any) {
		m["name"] = newName
		m["slug"] = newSlug
		m["identifiers"].(map[string]any)["url_scheme"] = newSlug
		m["identifiers"].(map[string]any)["github_org"] = newSlug // the release URLs carry the org
		// The domain and the addresses carry the old name too.
		m["domain"], m["support_email"], m["security_email"] = nil, nil, nil
	})
	commitAll(t, dir)

	out, err := sh(dir, "go", "run", "./product/gen", "-repo", "core", "-out", ".")
	mustPass(t, "gen -repo core", out, err)

	changed := strings.Fields(git(t, dir, "diff", "--name-only"))
	slices.Sort(changed)
	want := slices.Clone(coreOutputs)
	slices.Sort(want)
	if !slices.Equal(changed, want) {
		t.Fatalf("regenerated files = %v, want exactly %v", changed, want)
	}

	banned := []string{orig.Name, orig.Slug}
	if orig.Identifiers.URLScheme != nil {
		banned = append(banned, *orig.Identifiers.URLScheme)
	}
	for _, f := range coreOutputs {
		low := strings.ToLower(readFile(t, dir, f))
		for _, b := range banned {
			if strings.Contains(low, strings.ToLower(b)) {
				t.Errorf("%s still contains %q (any case)", f, b)
			}
		}
	}

	pkg, got := parseBrand(t, dir)
	if pkg != "brand" {
		t.Errorf("package = %q, want brand", pkg)
	}
	for k, v := range derive(loadProd(t, dir)) {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for _, f := range []string{"LICENSE", "CLA.md"} {
		if !strings.Contains(readFile(t, dir, f), newName) {
			t.Errorf("%s does not carry the new name", f)
		}
	}
}

// ---- AC3: release check ----

func TestF01_A3_releaseCheckListsEveryNull(t *testing.T) {
	data := readFile(t, root, "product/product.json")
	var doc any
	if err := json.Unmarshal([]byte(data), &doc); err != nil {
		t.Fatal(err)
	}
	nulls := nullPaths(doc, "")
	out, err := sh(root, "go", "run", "./product/check", "--release")
	if len(nulls) == 0 { // release-ready file: the check must pass
		mustPass(t, "check --release", out, err)
		return
	}
	mustFail(t, "check --release", out, err)
	for _, n := range nulls {
		if !regexp.MustCompile(`(?m)(^|[\s:])` + regexp.QuoteMeta(n) + `\s*$`).MatchString(out) {
			t.Errorf("output does not name null field %q:\n%s", n, out)
		}
	}
}

func TestF01_A3_plainCheckExitsZeroWithNulls(t *testing.T) {
	out, err := sh(root, "go", "run", "./product/check")
	mustPass(t, "check", out, err)
}

func TestF01_A3_releaseCheckNamesTheMissingField(t *testing.T) {
	dir := newCopy(t)
	editProduct(t, dir, func(m map[string]any) { fill(m, "") })
	out, err := sh(dir, "go", "run", "./product/check", "--release")
	mustPass(t, "check --release with every field set", out, err)

	editProduct(t, dir, func(m map[string]any) { m["security_email"] = nil })
	out, err = sh(dir, "go", "run", "./product/check", "--release")
	mustFail(t, "check --release with one null", out, err)
	if !strings.Contains(out, "security_email") {
		t.Errorf("output does not name security_email:\n%s", out)
	}
	if strings.Contains(out, "support_email") || strings.Contains(out, "legal_entity") {
		t.Errorf("output names a field that is set:\n%s", out)
	}
	out, err = sh(dir, "go", "run", "./product/check")
	mustPass(t, "check with one null", out, err)
}

// fill replaces every null by a value of the right type.
func fill(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		for k, c := range x {
			x[k] = fill(c, k)
		}
	case []any:
		for i, c := range x {
			x[i] = fill(c, key)
		}
	case nil:
		if strings.HasPrefix(key, "price_") {
			return json.Number("9")
		}
		switch key { // the fields with a format
		case "release_public_key": // padded Base64 of 32 bytes
			return base64.StdEncoding.EncodeToString(make([]byte, 32))
		case "apple_app_store_id": // the number of a store listing
			return "1234567890"
		}
		return "set"
	}
	return v
}

// ---- AC4: make check, run through core ----

func TestF01_A4_makeCheckPassesOnACleanCopy(t *testing.T) {
	dir := newCopy(t)
	out, err := sh(dir, "make", "check")
	mustPass(t, "make check", out, err)
}

func TestF01_A4_makeCheckFailsNamingFileAndLine(t *testing.T) {
	p := loadProd(t, root)
	for _, c := range []struct{ what, file, literal string }{
		{"slug in Go source", "internal/leak/leak.go", p.Slug},
		{"name in Go source", "internal/leak/leak.go", p.Name},
		{"upper-case slug in a text file", "docs/leak.txt", strings.ToUpper(p.Slug)},
		{"upper-case slug in a json file", "protocol/leak/leak.json", strings.ToUpper(p.Slug)},
	} {
		t.Run(c.what, func(t *testing.T) {
			dir := newCopy(t)
			body := "one\ntwo\nthree\n" + c.literal + "\n"
			switch filepath.Ext(c.file) {
			case ".go":
				body = "package leak\n\n// three\nconst X = \"" + c.literal + "\"\n"
			case ".json":
				body = "{\n\"a\": 1,\n\"b\": 2,\n\"c\": \"" + c.literal + "\"\n}\n"
			}
			writeFile(t, dir, c.file, body)
			commitAll(t, dir)
			out, err := sh(dir, "make", "check")
			mustFail(t, "make check with a leaked literal", out, err)
			if !strings.Contains(out, c.file+":4") {
				t.Errorf("output does not name %s:4:\n%s", c.file, out)
			}
		})
	}
}

// realModule returns identifiers.go_module of the committed product.json. The value is
// typed only there (D-46): every test reads it at run time.
func realModule(t *testing.T) string {
	t.Helper()
	gm := loadProd(t, root).Identifiers.GoModule
	if gm == nil {
		t.Fatal("product/product.json has identifiers.go_module null; core needs it set (R01, D-46)")
	}
	return *gm
}

// The mask of D-45 end to end in core: the exact go_module passes in an import, the
// bare slug still fails, alone on line 4 and next to the masked string.
func TestF01_A4_makeCheckMaskedImportStillFailsOnBareSlug(t *testing.T) {
	p, gm := loadProd(t, root), realModule(t)
	dir := newCopy(t)
	file := "internal/leak/leak.go"
	imp := "package leak\n\nimport \"" + gm + "/internal/brand\"\n"
	writeFile(t, dir, file, imp+"var _ = brand.Slug\n")
	commitAll(t, dir)
	out, err := sh(dir, "make", "check")
	mustPass(t, "make check with the masked import only", out, err)

	for _, c := range []struct{ what, line4 string }{
		{"bare slug alone on line 4", "const X = \"" + p.Slug + "\"\n"},
		{"bare slug next to the masked string", "const X = \"" + gm + "/internal/brand\" + \"" + p.Slug + "\"\n"},
	} {
		writeFile(t, dir, file, imp+c.line4)
		commitAll(t, dir)
		out, err = sh(dir, "make", "check")
		mustFail(t, "make check with "+c.what, out, err)
		if !strings.Contains(out, file+":4") {
			t.Errorf("%s: output does not name %s:4:\n%s", c.what, file, out)
		}
	}
}

// A second, different module path (the real one plus /v2) follows the same rule: after
// make rename the tree builds and make check exits 0 because the exact new go_module is
// masked; a bare slug planted afterwards still fails naming file:line.
func TestF01_A4_makeCheckAfterRenameToSecondSlugPath(t *testing.T) {
	p := loadProd(t, root)
	second := realModule(t) + "/v2"
	dir := newCopy(t)
	editProduct(t, dir, func(m map[string]any) { m["identifiers"].(map[string]any)["go_module"] = second })
	commitAll(t, dir)

	out, err := sh(dir, "make", "rename")
	mustPass(t, "make rename to the second path", out, err)
	if got := moduleLine(t, dir); got != second {
		t.Errorf("go.mod module = %q, want %q", got, second)
	}
	// At least one Go file imports the new path, so the mask is exercised on real imports.
	git(t, dir, "grep", "-l", "-F", second+"/internal/brand", "--", "*.go")
	out, err = sh(dir, "go", "build", "./...")
	mustPass(t, "go build ./... after make rename", out, err)
	commitAll(t, dir)
	out, err = sh(dir, "make", "check")
	mustPass(t, "make check after make rename to the second path", out, err)

	file := "internal/leak/leak.go"
	writeFile(t, dir, file, "package leak\n\n// three\nconst X = \""+p.Slug+"\"\n")
	commitAll(t, dir)
	out, err = sh(dir, "make", "check")
	mustFail(t, "make check with a bare slug after the rename", out, err)
	if !strings.Contains(out, file+":4") {
		t.Errorf("output does not name %s:4:\n%s", file, out)
	}
}

// ---- Edge case: slugs are restricted to [a-z][a-z0-9-]{1,30} ----

func TestF01_E1_slugIsRestricted(t *testing.T) {
	dir := newCopy(t)
	good := readFile(t, dir, "product/product.json")
	gen, check := tool(t, "./product/gen"), tool(t, "./product/check")
	for _, c := range []struct {
		slug string
		ok   bool
	}{
		{newSlug, true}, {"z9" + "-x", true}, {"a" + strings.Repeat("b", 30), true},
		{newName, false}, {"1" + newSlug, false}, {"z", false}, {"a" + strings.Repeat("b", 31), false},
		{"zeph_yr", false}, {"", false},
	} {
		writeFile(t, dir, "product/product.json", good)
		editProduct(t, dir, func(m map[string]any) { m["slug"] = c.slug })
		o1, e1 := sh(dir, gen, "-repo", "core", "-out", ".")
		o2, e2 := sh(dir, check)
		if c.ok {
			mustPass(t, "gen slug "+c.slug, o1, e1)
			mustPass(t, "check slug "+c.slug, o2, e2)
		} else {
			mustFail(t, "gen slug "+c.slug, o1, e1)
			mustFail(t, "check slug "+c.slug, o2, e2)
		}
	}
	writeFile(t, dir, "product/product.json", good)
	out, err := sh(dir, "make", "check")
	mustPass(t, "make check with a good slug", out, err)
	editProduct(t, dir, func(m map[string]any) { m["slug"] = "Bad_Slug" })
	out, err = sh(dir, "make", "check")
	mustFail(t, "make check with a bad slug", out, err)
}

// ---- make rename (slice C5) ----

// moduleLine returns the module path in dir/go.mod.
func moduleLine(t *testing.T, dir string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^module\s+(\S+)\s*$`).FindStringSubmatch(readFile(t, dir, "go.mod"))
	if m == nil {
		t.Fatalf("go.mod has no module line:\n%s", readFile(t, dir, "go.mod"))
	}
	return m[1]
}

func TestF01_C5_makeRenameFailsWhileGoModuleIsNull(t *testing.T) {
	dir := newCopy(t)
	// The committed file has go_module set (R01): null it in the copy first.
	editProduct(t, dir, func(m map[string]any) { m["identifiers"].(map[string]any)["go_module"] = nil })
	var doc any
	if err := json.Unmarshal([]byte(readFile(t, dir, "product/product.json")), &doc); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(nullPaths(doc, ""), "identifiers.go_module") {
		t.Fatal("the copy's product.json does not have identifiers.go_module null")
	}
	before := readFile(t, dir, "go.mod")
	out, err := sh(dir, "make", "rename")
	mustFail(t, "make rename with a null go_module", out, err)
	if !strings.Contains(out, "identifiers.go_module") {
		t.Errorf("output does not name identifiers.go_module:\n%s", out)
	}
	if got := readFile(t, dir, "go.mod"); got != before {
		t.Errorf("go.mod changed:\n%s", got)
	}
}

func TestF01_C5_makeRenameSetsTheModulePathAndTheCopyBuilds(t *testing.T) {
	const newMod = "example.invalid/renamed"
	dir := newCopy(t)
	old := moduleLine(t, dir)
	// A file that imports the old path, so the build proves the imports follow go.mod.
	writeFile(t, dir, "internal/uses/uses.go", "package uses\n\nimport \""+old+"/internal/brand\"\n\nconst N = brand.Slug\n")
	editProduct(t, dir, func(m map[string]any) { m["identifiers"].(map[string]any)["go_module"] = newMod })
	commitAll(t, dir)

	out, err := sh(dir, "make", "rename")
	mustPass(t, "make rename", out, err)
	if got := moduleLine(t, dir); got != newMod {
		t.Errorf("go.mod module = %q, want %q", got, newMod)
	}
	if u := readFile(t, dir, "internal/uses/uses.go"); strings.Contains(u, old) || !strings.Contains(u, newMod+"/internal/brand") {
		t.Errorf("import was not rewritten:\n%s", u)
	}
	out, err = sh(dir, "go", "build", "./...")
	mustPass(t, "go build ./... after make rename", out, err)
}

// The committed tree already holds the module path of product.json (R02): make rename
// changes nothing.
func TestF01_C5_makeRenameIsANoOpOnTheRealTree(t *testing.T) {
	dir := newCopy(t)
	out, err := sh(dir, "make", "rename")
	mustPass(t, "make rename on a copy of the real tree", out, err)
	if s := git(t, dir, "status", "--porcelain"); s != "" {
		t.Errorf("make rename changed the tree:\n%s\n%s", s, git(t, dir, "diff"))
	}
}

// While go_module is set no file outside product/ holds the development module path:
// not go.mod, not an import, not a comment or a doc (the gate's git grep, run on a
// copy so that untracked files count too).
func TestF01_C5_noTrackedFileHoldsTheDevModulePath(t *testing.T) {
	if loadProd(t, root).Identifiers.GoModule == nil { // dev build: the dev path is the module
		if got := moduleLine(t, root); got != devModule {
			t.Errorf("go_module is null but go.mod module = %q, want %q", got, devModule)
		}
		return
	}
	dir := newCopy(t)
	out, err := sh(dir, "git", "grep", "-n", "-F", "-e", devModule, "--", ".", ":!product")
	if err == nil {
		t.Errorf("files hold the development module path while go_module is set:\n%s", out)
		return
	}
	mustFail(t, "git grep", out, err)
	if out != "" { // exit 1 with no output means no match; anything else is a failed grep
		t.Errorf("git grep did not report a clean no-match:\n%s", out)
	}
}

// ---- make product ----

func TestF01_C1_makeProductCleanTree(t *testing.T) {
	dir := newCopy(t)
	for _, f := range coreOutputs { // make product must write them back, identical to the committed ones
		os.Remove(filepath.Join(dir, filepath.FromSlash(f)))
	}
	out, err := sh(dir, "make", "product")
	mustPass(t, "make product", out, err)
	for _, f := range coreOutputs {
		if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(f))); err != nil {
			t.Errorf("make product did not write %s", f)
		}
	}
	if s := git(t, dir, "status", "--porcelain"); s != "" {
		t.Errorf("make product changed a clean tree:\n%s", s)
	}
}

func TestF01_C1_makeProductRegeneratesAllThreeOutputs(t *testing.T) {
	dir := newCopy(t)
	want := map[string]string{}
	for _, f := range coreOutputs {
		want[f] = readFile(t, dir, f)
		writeFile(t, dir, f, "hand edited\n")
	}
	out, err := sh(dir, "make", "product")
	mustPass(t, "make product", out, err)
	for _, f := range coreOutputs {
		if got := readFile(t, dir, f); got != want[f] {
			t.Errorf("%s was not regenerated", f)
		}
	}
}

func TestF01_C1_makeProductFailsWhenProductJSONChangedWithoutRegenerating(t *testing.T) {
	dir := newCopy(t)
	editProduct(t, dir, func(m map[string]any) { m["name"] = newName })
	commitAll(t, dir)
	out, err := sh(dir, "make", "product")
	mustFail(t, "make product with stale outputs", out, err)

	commitAll(t, dir) // the regenerated files
	out, err = sh(dir, "make", "product")
	mustPass(t, "make product after committing the regenerated files", out, err)
}

func TestF01_C1_makeProductFailsWhenAGeneratedFileIsStale(t *testing.T) {
	for _, f := range coreOutputs {
		t.Run(f, func(t *testing.T) {
			dir := newCopy(t)
			writeFile(t, dir, f, readFile(t, dir, f)+"stale edit\n")
			commitAll(t, dir)
			out, err := sh(dir, "make", "product")
			mustFail(t, "make product with stale "+f, out, err)
		})
	}
}

// ---- Generated files: marker and content ----

func TestF01_C1_generatedFilesCarryTheMarker(t *testing.T) {
	marker := regexp.MustCompile(`Code generated by .+\. DO NOT EDIT\.`)
	for _, f := range coreOutputs {
		text := readFile(t, root, f)
		first, _, _ := strings.Cut(text, "\n")
		if f == "LICENSE" {
			// GitHub shows the licence only when nothing stands above its text.
			if strings.TrimSpace(first) != "GNU AFFERO GENERAL PUBLIC LICENSE" {
				t.Errorf("LICENSE starts with %q, want the title of the licence", first)
			}
			_, first, _ = strings.Cut(text, "\n<https://www.gnu.org/licenses/>.\n\n")
			first, _, _ = strings.Cut(first, "\n")
		}
		if !marker.MatchString(first) {
			t.Errorf("%s: line %q has no generated marker", f, first)
		}
	}
	first, _, _ := strings.Cut(readFile(t, root, "internal/brand/brand_gen.go"), "\n")
	if !strings.HasPrefix(first, "// ") {
		t.Errorf("brand_gen.go marker is not a Go comment: %q", first)
	}
}

func TestF01_C1_brandConstantsAreDerivedFromProductJSON(t *testing.T) {
	pkg, got := parseBrand(t, root)
	if pkg != "brand" {
		t.Errorf("package = %q, want brand", pkg)
	}
	for k, want := range derive(loadProd(t, root)) {
		if g, ok := got[k]; !ok || g != want {
			t.Errorf("%s = %q (present %v), want %q", k, g, ok, want)
		}
	}
}

// The 13 constants S03 added (OS service names, pipes, default endpoints, release URLs, relay
// allowance) and the second default relay are present, non-empty and follow product.json: the committed file, then a copy with
// a domain, hosts, org and allowance changed, regenerated.
func TestF01_C1_coreNameAndEndpointConstantsFollowProductJSON(t *testing.T) {
	added := []string{
		"SystemdUnit", "LaunchAgentLabel", "ScheduledTaskName", "WindowsServiceName", "CtlPipe", "HookPipe",
		"KeychainLabel", "DefaultRelayURL", "SecondRelayURL", "PushGatewayURL", "ReleaseAPIURL", "ReleaseDownloadURL",
		"SelfHostRelayFreeGBMonth", "SelfHostRelayThrottleKbps",
	}
	check := func(dir string) {
		t.Helper()
		_, got := parseBrand(t, dir)
		want := derive(loadProd(t, dir))
		for _, k := range added {
			if got[k] == "" || got[k] != want[k] {
				t.Errorf("%s = %q, want %q", k, got[k], want[k])
			}
		}
	}
	check(root)

	dir := newCopy(t)
	editProduct(t, dir, func(m map[string]any) {
		m["domain"] = "example.test"
		m["identifiers"].(map[string]any)["github_org"] = newSlug + "-org"
		m["hosts"].(map[string]any)["relay"] = "rly"
		m["hosts"].(map[string]any)["push"] = "psh"
		m["self_host_relay"] = map[string]any{"free_gb_month": 7, "throttle_kbps": 128}
	})
	commitAll(t, dir)
	out, err := sh(dir, "go", "run", "./product/gen", "-repo", "core", "-out", ".")
	mustPass(t, "gen -repo core", out, err)
	check(dir)
	_, got := parseBrand(t, dir)
	for k, want := range map[string]string{
		"DefaultRelayURL": "wss://rly.example.test", "PushGatewayURL": "https://psh.example.test",
		"SecondRelayURL":           "wss://rly2.example.test",
		"SelfHostRelayFreeGBMonth": "7", "SelfHostRelayThrottleKbps": "128",
	} {
		if got[k] != want {
			t.Errorf("%s = %q, want %q", k, got[k], want)
		}
	}
	if !strings.HasPrefix(got["LaunchAgentLabel"], "test.example.") {
		t.Errorf("LaunchAgentLabel = %q, want the reversed domain first", got["LaunchAgentLabel"])
	}
	if !strings.Contains(got["ReleaseAPIURL"], "/repos/"+newSlug+"-org/") {
		t.Errorf("ReleaseAPIURL = %q does not carry the org", got["ReleaseAPIURL"])
	}
}

func TestF01_C1_licenseHasTheCopyrightBlockAndAGPLText(t *testing.T) {
	p := loadProd(t, root)
	lic := readFile(t, root, "LICENSE")
	if !strings.Contains(lic, "\n"+p.Name+"\n") {
		t.Errorf("LICENSE does not carry the product name on its own line")
	}
	if !regexp.MustCompile(`(?m)^Copyright \(C\) \d{4} ` + regexp.QuoteMeta(p.entity()) + `$`).MatchString(lic) {
		t.Errorf("LICENSE has no copyright line for %q", p.entity())
	}
	if !strings.Contains(lic, "\nSPDX-License-Identifier: AGPL-3.0-only\n") {
		t.Error("LICENSE has no SPDX AGPL-3.0-only line")
	}
	for _, s := range []string{"GNU AFFERO GENERAL PUBLIC LICENSE", "Version 3, 19 November 2007", "END OF TERMS AND CONDITIONS"} {
		if !strings.Contains(lic, s) {
			t.Errorf("LICENSE lacks %q", s)
		}
	}
	// The licence text is the verbatim one the generator embeds.
	agpl := strings.TrimSpace(readFile(t, root, "product/gen/templates/agpl.txt"))
	if !strings.Contains(lic, agpl) {
		t.Error("LICENSE does not contain the verbatim AGPL-3.0 text")
	}
}

func TestF01_C1_claNamesTheLegalEntityAndHasEightClauses(t *testing.T) {
	p := loadProd(t, root)
	cla := readFile(t, root, "CLA.md")
	if strings.Contains(strings.ToLower(cla), "placeholder") {
		t.Error("CLA.md still calls itself a placeholder")
	}
	if !strings.Contains(cla, "\nLegal entity: "+p.entity()+"\n") {
		t.Errorf("CLA.md has no line %q", "Legal entity: "+p.entity())
	}
	if party := "between You and " + p.entity() + ` (the "Licensee")`; !strings.Contains(cla, party) {
		t.Errorf("CLA.md does not name the other party: want %q", party)
	}
	if !strings.Contains(cla, p.Name) {
		t.Error("CLA.md does not carry the product name")
	}
	var clauses []string
	for _, m := range regexp.MustCompile(`(?m)^## (\d+)\. \S`).FindAllStringSubmatch(cla, -1) {
		clauses = append(clauses, m[1])
	}
	if want := []string{"1", "2", "3", "4", "5", "6", "7", "8"}; !slices.Equal(clauses, want) {
		t.Errorf("CLA.md clause numbers = %v, want %v", clauses, want)
	}
}

// ---- Skeleton files ----

func TestF01_C1_goMod(t *testing.T) {
	// The module path is identifiers.go_module when set, else the development path.
	want := devModule
	if gm := loadProd(t, root).Identifiers.GoModule; gm != nil {
		want = *gm
	}
	mod := readFile(t, root, "go.mod")
	if first, _, _ := strings.Cut(mod, "\n"); first != "module "+want {
		t.Errorf("go.mod line 1 = %q, want %q", first, "module "+want)
	}
	if got := moduleLine(t, root); got != want {
		t.Errorf("go.mod module = %q, want %q", got, want)
	}
	if !regexp.MustCompile(`(?m)^go 1\.27\.5\s*$`).MatchString(mod) {
		t.Errorf("go.mod has no go 1.27.5 line:\n%s", mod)
	}
}

func TestF01_C1_goWork(t *testing.T) {
	work := readFile(t, root, "go.work")
	if !regexp.MustCompile(`(?m)^go 1\.27\.5\s*$`).MatchString(work) {
		t.Errorf("go.work has no go 1.27.5 directive:\n%s", work)
	}
	var uses []string
	in := false
	for _, l := range strings.Split(work, "\n") {
		l, _, _ = strings.Cut(l, "//")
		l = strings.TrimSpace(l)
		switch {
		case in && l == ")":
			in = false
		case in && l != "":
			uses = append(uses, l)
		case l == "use (":
			in = true
		case strings.HasPrefix(l, "use "):
			uses = append(uses, strings.TrimSpace(strings.TrimPrefix(l, "use ")))
		}
	}
	slices.Sort(uses)
	if !slices.Equal(uses, []string{".", "./product"}) {
		t.Errorf("go.work uses %v, want [. ./product]", uses)
	}
}

func TestF01_C1_versionsDocNamesGo(t *testing.T) {
	if !regexp.MustCompile(`(?im)^.*\bgo\b.*1\.27\.5.*$`).MatchString(readFile(t, root, "docs/VERSIONS.md")) {
		t.Error("docs/VERSIONS.md has no line that pins Go 1.27.5")
	}
}

func TestF01_C1_makefileTargets(t *testing.T) {
	mk := readFile(t, root, "Makefile")
	for _, target := range []string{"product", "rename", "check", "gate"} {
		if !regexp.MustCompile(`(?m)^` + target + `:`).MatchString(mk) {
			t.Errorf("Makefile has no %q target", target)
		}
	}
	// A directory named product exists, so without .PHONY make says "Nothing to be done".
	for _, target := range []string{"product", "rename"} {
		if !regexp.MustCompile(`(?m)^\.PHONY:.*\b` + target + `\b`).MatchString(mk) {
			t.Errorf("Makefile does not declare %s as .PHONY", target)
		}
	}
}

func squash(s string) string { return strings.Join(strings.Fields(s), " ") }

func TestF01_C1_makefileRecipes(t *testing.T) {
	out, err := sh(root, "make", "-n", "product")
	mustPass(t, "make -n product", out, err)
	for _, s := range []string{"./product/gen", "-repo core", "git diff --exit-code"} {
		if !strings.Contains(squash(out), s) {
			t.Errorf("make product does not run %q:\n%s", s, out)
		}
	}
	out, err = sh(root, "make", "-n", "rename")
	mustPass(t, "make -n rename", out, err)
	for _, s := range []string{"./product/gen -rename", "-repo core"} {
		if !strings.Contains(squash(out), s) {
			t.Errorf("make rename does not run %q:\n%s", s, out)
		}
	}
	out, err = sh(root, "make", "-n", "check")
	mustPass(t, "make -n check", out, err)
	if !strings.Contains(squash(out), "go run ./product/check") {
		t.Errorf("make check does not run go run ./product/check:\n%s", out)
	}
	// The core gate lines that apply at M0 (SPEC 9, PLAN C1), without recursing into the tests.
	out, err = sh(root, "make", "-n", "gate")
	mustPass(t, "make -n gate", out, err)
	for _, s := range []string{
		"./product/gen", "git diff --exit-code", "gofmt -l", "go vet ./...", "go build ./...",
		"go test -race -count=1 ./...", "go run ./product/check", "CGO_ENABLED=0", "./cmd/...", "git grep",
		"go run ./protocol/cmd/vectors --verify", "go run ./protocol/cmd/schema --check-fixtures",
	} {
		if !strings.Contains(squash(out), s) {
			t.Errorf("make gate does not run %q:\n%s", s, out)
		}
	}
}

func TestF01_C1_makeCheckOnACleanCopy(t *testing.T) {
	dir := newCopy(t)
	out, err := sh(dir, "make", "check")
	mustPass(t, "make check", out, err)
}

// ---- The M0 gate lines that touch the skeleton ----

// The SPEC 9 cross-compile loop, verbatim. A-12 assumed it exits 0 while cmd/ does
// not exist; with Go 1.27.4 it needs the directory to exist.
func TestF01_C1_crossCompileLoopExitsZero(t *testing.T) {
	loop := `for os in linux darwin windows; do for arch in amd64 arm64; do ` +
		`GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -o /dev/null ./cmd/... || exit 1; done; done`
	out, err := sh(root, "sh", "-c", loop)
	mustPass(t, "cross-compile loop", out, err)
}

// No leftover markers outside docs/, *.md and the product submodule. The words are
// built from pieces so this file passes the check it implements.
func TestF01_C1_noLeftoverMarkers(t *testing.T) {
	re := regexp.MustCompile(`\b(?:` + strings.Join([]string{"TO" + "DO", "FIX" + "ME", "X" + "XX", "HA" + "CK"}, "|") + `)\b`)
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case d.IsDir() && (rel == ".git" || rel == "product" || rel == "docs"):
			return filepath.SkipDir
		case d.IsDir() || filepath.Ext(p) == ".md" || !d.Type().IsRegular():
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for i, l := range strings.Split(string(data), "\n") {
			if re.MatchString(l) {
				t.Errorf("%s:%d holds a leftover marker", rel, i+1)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
