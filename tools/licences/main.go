// Command licences writes THIRD-PARTY-LICENSES.txt at the root of the module: the licence
// and notice texts of Go and of every module with a package inside a program of ./cmd, on
// any of the released systems and architectures. The same input gives the same bytes.
//
//	go run ./tools/licences           write the file
//	go run ./tools/licences --check   write nothing, fail when the file is out of date
//
// A module whose licence it does not recognise, or that has no licence file, is an error and
// nothing is written.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
)

const outName = "THIRD-PARTY-LICENSES.txt"

// The licences the tool recognises, in the order the table names them. All of them can be
// used together with AGPL-3.0-only.
const (
	idApache       = "Apache-2.0"
	idBSD2         = "BSD-2-Clause"
	idBSD3         = "BSD-3-Clause"
	idISC          = "ISC"
	idMIT          = "MIT"
	idMPL          = "MPL-2.0"
	idPublicDomain = "Public domain"
)

var licenceOrder = []string{idApache, idBSD2, idBSD3, idISC, idMIT, idMPL, idPublicDomain}

// file is one licence or notice file of a module. Name is relative to the module root, with
// forward slashes.
type file struct{ Name, Text string }

type module struct {
	Name, Version string
	Files         []file
}

// listed is the part of `go list -deps -json` the tool reads.
type listed struct {
	Dir      string
	Standard bool
	Module   *listedModule
}

type listedModule struct {
	Path, Version, Dir string
	Main               bool
	Replace            *listedModule
}

// found is a module with the directories of its packages that are in a program.
type found struct {
	version, dir string
	pkgDirs      map[string]bool
}

func main() {
	root, err := moduleRoot()
	if err != nil {
		fmt.Fprintln(os.Stderr, "licences:", err)
		os.Exit(1)
	}
	gen := func() ([]byte, error) { return generate(root) }
	os.Exit(run(os.Args[1:], filepath.Join(root, outName), gen, os.Stdout, os.Stderr))
}

// run writes the output of gen to path, or with --check compares the two.
func run(args []string, path string, gen func() ([]byte, error), out, diag io.Writer) int {
	flags := flag.NewFlagSet("licences", flag.ContinueOnError)
	flags.SetOutput(diag)
	check := flags.Bool("check", false, "write nothing, fail when "+outName+" is out of date")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 {
		fmt.Fprintln(diag, "licences: unexpected argument")
		return 2
	}
	var old []byte
	if *check {
		var err error
		old, err = os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(out, "licences: check skipped, %s does not exist yet; create it with: go run ./tools/licences\n", outName)
			return 0
		}
		if err != nil {
			fmt.Fprintln(diag, "licences:", err)
			return 1
		}
	}
	data, err := gen()
	if err != nil {
		fmt.Fprintln(diag, "licences:", err)
		return 1
	}
	if *check {
		// A checkout on Windows may have turned the line ends into CRLF.
		if normalise(string(old)) != string(data) {
			fmt.Fprintf(diag, "licences: %s is out of date; run: go run ./tools/licences\n", outName)
			return 1
		}
		return 0
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		fmt.Fprintln(diag, "licences:", err)
		return 1
	}
	return 0
}

func moduleRoot() (string, error) {
	out, err := goCommand("", nil, "env", "GOMOD")
	if err != nil {
		return "", err
	}
	gomod := strings.TrimSpace(string(out))
	if gomod == "" || gomod == os.DevNull {
		return "", errors.New("run this inside the module")
	}
	return filepath.Dir(gomod), nil
}

func goCommand(dir string, env []string, args ...string) ([]byte, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("go %s: %w: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// generate reads the module at root and returns the content of the file.
func generate(root string) ([]byte, error) {
	mods := map[string]*found{}
	for _, system := range []string{"linux", "darwin", "windows"} {
		for _, arch := range []string{"amd64", "arm64"} {
			env := []string{"GOOS=" + system, "GOARCH=" + arch, "CGO_ENABLED=0", "GOWORK=off"}
			// The empty -tags overrides one that GOFLAGS might carry.
			out, err := goCommand(root, env, "list", "-tags=", "-deps", "-json=Dir,Standard,Module", "./cmd/...")
			if err != nil {
				return nil, fmt.Errorf("%s/%s: %w", system, arch, err)
			}
			if err := addPackages(mods, bytes.NewReader(out)); err != nil {
				return nil, fmt.Errorf("%s/%s: %w", system, arch, err)
			}
		}
	}

	goModule, err := goItself(root)
	if err != nil {
		return nil, err
	}
	all := []module{goModule}
	for name, m := range mods {
		files, err := readFiles(m.dir, m.pkgDirs)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", name, m.version, err)
		}
		all = append(all, module{Name: name, Version: m.version, Files: files})
	}
	return render(all)
}

// addPackages adds the modules of one `go list -deps -json` stream. The standard library is
// part of Go, and the main module is this repository.
func addPackages(mods map[string]*found, stream io.Reader) error {
	dec := json.NewDecoder(stream)
	for {
		var p listed
		if err := dec.Decode(&p); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("reading go list: %w", err)
		}
		if p.Standard || p.Module == nil || p.Module.Main {
			continue
		}
		src := p.Module
		if src.Replace != nil {
			src = src.Replace
		}
		m := mods[p.Module.Path]
		if m == nil {
			m = &found{version: src.Version, dir: src.Dir, pkgDirs: map[string]bool{}}
			mods[p.Module.Path] = m
		}
		m.pkgDirs[p.Dir] = true
	}
}

// goItself is the entry of Go: the version of go.mod and the licence in GOROOT.
func goItself(root string) (module, error) {
	out, err := goCommand(root, nil, "mod", "edit", "-json")
	if err != nil {
		return module{}, err
	}
	var gomod struct{ Go string }
	if err := json.Unmarshal(out, &gomod); err != nil {
		return module{}, fmt.Errorf("reading go.mod: %w", err)
	}
	if gomod.Go == "" {
		return module{}, errors.New("go.mod has no go version")
	}
	out, err = goCommand(root, nil, "env", "GOROOT")
	if err != nil {
		return module{}, err
	}
	text, err := goLicence(strings.TrimSpace(string(out)))
	if err != nil {
		return module{}, fmt.Errorf("no licence file in GOROOT for Go %s: %w", gomod.Go, err)
	}
	return module{Name: "Go", Version: gomod.Go, Files: []file{{"LICENSE", text}}}, nil
}

// goLicence reads the licence of Go. Homebrew installs Go in <version>/libexec and moves the
// licence one folder up. No other folder outside GOROOT is looked at.
func goLicence(goroot string) (string, error) {
	text, err := os.ReadFile(filepath.Join(goroot, "LICENSE"))
	if errors.Is(err, fs.ErrNotExist) && filepath.Base(goroot) == "libexec" {
		text, err = os.ReadFile(filepath.Join(filepath.Dir(goroot), "LICENSE"))
	}
	return string(text), err
}

// readFiles returns the licence and notice files of the module in root: those at the root,
// and those between the root and each package that is in a program.
func readFiles(root string, pkgDirs map[string]bool) ([]file, error) {
	dirs := map[string]bool{".": true}
	for dir := range pkgDirs {
		rel, err := filepath.Rel(root, dir)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, errors.New("a package lies outside its module")
		}
		for ; rel != "."; rel = filepath.Dir(rel) {
			dirs[rel] = true
		}
	}
	var files []file
	for dir := range dirs {
		entries, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if !e.Type().IsRegular() || !(isLicenceFile(e.Name()) || isNoticeFile(e.Name())) {
				continue
			}
			text, err := os.ReadFile(filepath.Join(root, dir, e.Name()))
			if err != nil {
				return nil, err
			}
			files = append(files, file{filepath.ToSlash(filepath.Join(dir, e.Name())), string(text)})
		}
	}
	return files, nil
}

func isSource(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".go", ".s", ".c", ".h", ".py", ".sh":
		return true
	}
	return false
}

// isThirdParty reports a list of the notices of other projects. It names many licences,
// some for material that is not compiled, so it is copied and not classified.
func isThirdParty(upper string) bool {
	joined := strings.NewReplacer("-", "", "_", "").Replace(upper)
	return strings.Contains(joined, "3RDPARTY") || strings.Contains(joined, "THIRDPARTY")
}

// isLicenceFile reports a file whose licence has to be recognised.
func isLicenceFile(name string) bool {
	upper := strings.ToUpper(name)
	if isSource(name) || isThirdParty(upper) {
		return false
	}
	return strings.Contains(upper, "LICENSE") || strings.Contains(upper, "LICENCE") ||
		strings.HasPrefix(upper, "COPYING")
}

// isNoticeFile reports a file that goes into the output as it is.
func isNoticeFile(name string) bool {
	upper := strings.ToUpper(name)
	if isSource(name) {
		return false
	}
	return isThirdParty(upper) || strings.HasPrefix(upper, "NOTICE") ||
		strings.HasPrefix(upper, "PATENTS") || strings.HasPrefix(upper, "COPYRIGHT")
}

// isPointer reports a file that holds one web address and no licence text, as the one for
// the logo of a module does.
func isPointer(text string) bool {
	f := strings.Fields(text)
	return len(f) == 1 && (strings.HasPrefix(f[0], "https://") || strings.HasPrefix(f[0], "http://"))
}

// classify returns the licences whose fixed sentences are all in the text, or nil when
// there is none or the text adds a restriction that is known.
func classify(text string) []string {
	t := strings.ToLower(strings.Join(strings.Fields(text), " "))
	has := func(sentences ...string) bool {
		for _, s := range sentences {
			if !strings.Contains(t, s) {
				return false
			}
		}
		return true
	}
	// Each of these turns a permissive text into one that does not fit AGPL-3.0-only.
	for _, restriction := range []string{"good, not evil", "commons clause", "advertising materials mentioning"} {
		if has(restriction) {
			return nil
		}
	}

	var ids []string
	if has("apache license", "version 2.0, january 2004",
		"terms and conditions for use, reproduction, and distribution", "grant of patent license") {
		ids = append(ids, idApache)
	}
	if has("redistribution and use in source and binary forms, with or without modification, are permitted provided that the following conditions are met",
		"redistributions of source code must retain the above copyright",
		"redistributions in binary form must reproduce the above copyright",
		"this software is provided") {
		if has("endorse or promote products derived from") {
			ids = append(ids, idBSD3)
		} else {
			ids = append(ids, idBSD2)
		}
	}
	const iscEnd = " this software for any purpose with or without fee is hereby granted, provided that the above copyright notice and this permission notice appear in all copies"
	if has("permission to use, copy, modify, and/or distribute"+iscEnd) ||
		has("permission to use, copy, modify, and distribute"+iscEnd) {
		ids = append(ids, idISC)
	}
	if has("permission is hereby granted, free of charge, to any person obtaining a copy",
		"the above copyright notice and this permission notice",
		"shall be included in all copies or substantial portions of the software",
		"without warranty of any kind") {
		ids = append(ids, idMIT)
	}
	if has("mozilla public license version 2.0", "covered software is provided under this license on an") {
		ids = append(ids, idMPL)
	}
	if has("has been dedicated to the public domain by the authors") ||
		has("this is free and unencumbered software released into the public domain") {
		ids = append(ids, idPublicDomain)
	}
	return ids
}

// licenceOf names the licences of a module. It needs a licence file at the module root, and
// every licence file has to be one the tool recognises.
func licenceOf(m module) (string, error) {
	seen := map[string]bool{}
	atRoot := false
	for _, f := range m.Files {
		name := f.Name[strings.LastIndex(f.Name, "/")+1:]
		if !isLicenceFile(name) || isPointer(f.Text) {
			continue
		}
		ids := classify(f.Text)
		if len(ids) == 0 {
			return "", fmt.Errorf("%s %s: unknown licence in %s", m.Name, m.Version, f.Name)
		}
		for _, id := range ids {
			seen[id] = true
		}
		atRoot = atRoot || name == f.Name
	}
	if !atRoot {
		return "", fmt.Errorf("%s %s: no licence file", m.Name, m.Version)
	}
	var names []string
	for _, id := range licenceOrder {
		if seen[id] {
			names = append(names, id)
		}
	}
	return strings.Join(names, ", "), nil
}

// sourceURL is where the exact source of a module version can be downloaded. The module
// proxy writes a capital letter as "!" and the small letter.
func sourceURL(name, version string) string {
	escape := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			if r >= 'A' && r <= 'Z' {
				b.WriteByte('!')
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		}
		return b.String()
	}
	return "https://proxy.golang.org/" + escape(name) + "/@v/" + escape(version) + ".zip"
}

// normalise gives a text LF line ends and no byte order mark.
func normalise(s string) string {
	return strings.ReplaceAll(strings.TrimPrefix(s, "\ufeff"), "\r\n", "\n")
}

// render returns the content of the file. The order of mods and of their files does not
// matter. It returns an error that names every module without a recognised licence.
func render(mods []module) ([]byte, error) {
	mods = slices.Clone(mods)
	slices.SortFunc(mods, func(a, b module) int { return strings.Compare(a.Name, b.Name) })

	var table, texts bytes.Buffer
	var bad []error
	w := tabwriter.NewWriter(&table, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Name\tVersion\tLicence")
	rule := strings.Repeat("=", 80)
	for _, m := range mods {
		licence, err := licenceOf(m)
		if err != nil {
			bad = append(bad, err)
			continue
		}
		if strings.Contains(licence, idMPL) {
			licence += " (source: " + sourceURL(m.Name, m.Version) + ")"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", m.Name, m.Version, licence)

		fmt.Fprintf(&texts, "\n%s\n%s %s\n%s\n", rule, m.Name, m.Version, rule)
		files := slices.Clone(m.Files)
		slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.Name, b.Name) })
		for _, f := range files {
			fmt.Fprintf(&texts, "\n--- %s ---\n\n%s\n", f.Name, strings.TrimRight(normalise(f.Text), "\n"))
		}
	}
	if len(bad) > 0 {
		return nil, errors.Join(bad...)
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	out.WriteString("Third-party licences\n\n" +
		"The programs of this repository contain the software below. The table is\n" +
		"followed by the licence and notice files of each entry, in full.\n\n")
	out.Write(table.Bytes())
	out.Write(texts.Bytes())
	return out.Bytes(), nil
}
