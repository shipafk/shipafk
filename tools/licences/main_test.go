package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Short samples: only the sentences the tool looks for, with the line breaks of real files.
const sampleMIT = `Permission is hereby granted, free of charge, to any person obtaining a
copy of this software, to deal in the Software without restriction. The above copyright
notice and this permission notice shall be included in all copies or substantial
portions of the Software. THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND.`

const sampleBSD2 = `Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are met:
1. Redistributions of source code must retain the above copyright notice.
2. Redistributions in binary form must reproduce the above copyright notice.
THIS SOFTWARE IS PROVIDED "AS IS".`

const sampleBSD3 = sampleBSD2 + `
3. Neither the name of the holder may be used to endorse or promote
products derived from this software.`

const sampleISC = `Permission to use, copy, modify, and/or distribute this software for any
purpose with or without fee is hereby granted, provided that the above
copyright notice and this permission notice appear in all copies.`

const sampleApache = `                              Apache License
                        Version 2.0, January 2004
   TERMS AND CONDITIONS FOR USE, REPRODUCTION, AND DISTRIBUTION
   3. Grant of Patent License.`

const sampleMPL = `Mozilla Public License Version 2.0
Covered Software is provided under this License on an "as is" basis.`

const samplePublic = `All of the code and documentation in SQLite has been dedicated to the
public domain by the authors.`

const sampleUnlicense = `This is free and unencumbered software released into the public domain.`

func TestClassifyRecognisesEachLicence(t *testing.T) {
	for _, c := range []struct{ name, text, want string }{
		{"MIT", sampleMIT, idMIT},
		{"BSD 2", sampleBSD2, idBSD2},
		{"BSD 3", sampleBSD3, idBSD3},
		{"ISC", sampleISC, idISC},
		{"ISC with and", strings.Replace(sampleISC, "and/or", "and", 1), idISC},
		{"Apache", sampleApache, idApache},
		{"MPL", sampleMPL, idMPL},
		{"public domain", samplePublic, idPublicDomain},
		{"Unlicense", sampleUnlicense, idPublicDomain},
		{"CRLF", strings.ReplaceAll(sampleMIT, "\n", "\r\n"), idMIT},
	} {
		if got := classify(c.text); !slices.Equal(got, []string{c.want}) {
			t.Errorf("%s: classify = %v, want %s", c.name, got, c.want)
		}
	}
}

func TestClassifyRefusesACloseText(t *testing.T) {
	change := func(text, old, new string) string {
		out := strings.Replace(text, old, new, 1)
		if out == text {
			t.Fatalf("sample does not contain %q", old)
		}
		return out
	}
	for _, c := range []struct{ name, text string }{
		{"MIT without the notice condition", change(sampleMIT, "shall be included in all copies", "may be included in all copies")},
		{"MIT with the JSON restriction", sampleMIT + "\nThe Software shall be used for Good, not Evil."},
		{"MIT with the Commons Clause", sampleMIT + "\nCommons Clause License Condition v1.0"},
		{"BSD without the binary condition", change(sampleBSD2, "in binary form must reproduce", "in binary form may reproduce")},
		{"BSD with 4 clauses", sampleBSD3 + "\nAll advertising materials mentioning features of this software must say so."},
		{"ISC without the condition", change(sampleISC, "provided that the above", "whether or not the above")},
		{"Apache 1.1", change(sampleApache, "Version 2.0, January 2004", "Version 1.1")},
		{"MPL 1.1", change(sampleMPL, "Version 2.0", "Version 1.1")},
		{"public domain in passing", "Parts of this may be in the public domain."},
		{"GPL", "GNU GENERAL PUBLIC LICENSE\nVersion 2, June 1991"},
		{"empty", ""},
	} {
		if got := classify(c.text); got != nil {
			t.Errorf("%s: classify = %v, want none", c.name, got)
		}
	}
}

// moduleDir writes the files into a new directory and returns it.
func moduleDir(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, text := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestAllLicenceAndNoticeFilesAreInTheOutput(t *testing.T) {
	root := moduleDir(t, map[string]string{
		"LICENSE":              "first-marker\n" + sampleBSD3,
		"LICENSE-SQLITE":       "second-marker\n" + samplePublic,
		"LICENSE-LOGO":         "https://example.com/logo\n",
		"LICENSE-3RD-PARTY.md": "third-marker",
		"PATENTS":              "patent-marker",
		"used/LICENSE":         "nested-marker\n" + sampleMIT,
		"used/deeper/code.go":  "package deeper",
		"unused/LICENSE":       "unused-marker",
		"license.go":           "source-marker",
		"README.md":            "readme-marker",
	})
	files, err := readFiles(root, map[string]bool{filepath.Join(root, "used", "deeper"): true})
	if err != nil {
		t.Fatal(err)
	}
	out, err := render([]module{{Name: "example.com/two", Version: "v1.0.0", Files: files}})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"first-marker", "second-marker", "third-marker", "patent-marker",
		"nested-marker", "https://example.com/logo", "BSD-3-Clause, MIT, Public domain"} {
		if !strings.Contains(string(out), want) {
			t.Errorf("output lacks %q", want)
		}
	}
	for _, not := range []string{"unused-marker", "source-marker", "readme-marker", root} {
		if strings.Contains(string(out), not) {
			t.Errorf("output holds %q", not)
		}
	}
}

func TestOutputDoesNotDependOnTheOrder(t *testing.T) {
	a := module{"example.com/a", "v1.0.0", []file{{"LICENSE", sampleMIT}, {"NOTICE", "notice"}}}
	b := module{"example.com/b", "v2.0.0", []file{{"LICENSE", sampleISC}}}
	first, err := render([]module{a, b})
	if err != nil {
		t.Fatal(err)
	}
	a.Files = []file{a.Files[1], a.Files[0]}
	second, err := render([]module{b, a})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Errorf("the order changed the output:\n%s\n---\n%s", first, second)
	}
	if strings.Index(string(first), "example.com/a") > strings.Index(string(first), "example.com/b") {
		t.Error("the table is not sorted by name")
	}
}

func TestMPLNamesWhereTheSourceIs(t *testing.T) {
	out, err := render([]module{{"example.com/Big", "v1.2.3", []file{{"LICENSE", sampleMPL}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := "MPL-2.0 (source: https://proxy.golang.org/example.com/!big/@v/v1.2.3.zip)"
	if !strings.Contains(string(out), want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

func TestRenderNamesEveryModuleItRefuses(t *testing.T) {
	out, err := render([]module{
		{"example.com/good", "v1.0.0", []file{{"LICENSE", sampleMIT}}},
		{"example.com/unknown", "v1.0.0", []file{{"LICENSE", "All rights reserved."}}},
		{"example.com/second", "v1.0.0", []file{{"LICENSE", sampleMIT}, {"LICENSE-X", "All rights reserved."}}},
		{"example.com/none", "v1.0.0", nil},
		{"example.com/notice", "v1.0.0", []file{{"NOTICE", sampleMIT}}},
		{"example.com/nested", "v1.0.0", []file{{"sub/LICENSE", sampleMIT}}},
	})
	if err == nil || out != nil {
		t.Fatalf("render = %d bytes, %v; want an error and no output", len(out), err)
	}
	for _, name := range []string{"unknown", "second", "none", "notice", "nested"} {
		if !strings.Contains(err.Error(), "example.com/"+name+" ") {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}
	if strings.Contains(err.Error(), "example.com/good") {
		t.Errorf("the error names a good module: %v", err)
	}
}

func TestAddPackagesSkipsGoAndTheMainModule(t *testing.T) {
	stream := `{"Dir":"/go/fmt","Standard":true}
{"Dir":"/repo/cmd/x","Module":{"Path":"example.com/main","Main":true}}
{"Dir":"/mod/a/p","Module":{"Path":"example.com/a","Version":"v1.0.0","Dir":"/mod/a"}}
{"Dir":"/mod/a/q","Module":{"Path":"example.com/a","Version":"v1.0.0","Dir":"/mod/a"}}`
	mods := map[string]*found{}
	if err := addPackages(mods, strings.NewReader(stream)); err != nil {
		t.Fatal(err)
	}
	a := mods["example.com/a"]
	if len(mods) != 1 || a == nil || a.version != "v1.0.0" || len(a.pkgDirs) != 2 {
		t.Errorf("modules = %v", mods)
	}
}

func TestAFailureWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), outName)
	gen := func() ([]byte, error) { return nil, errors.New("example.com/x v1.0.0: no licence file") }
	var out, diag bytes.Buffer
	if code := run(nil, path, gen, &out, &diag); code == 0 {
		t.Error("run succeeded")
	}
	if !strings.Contains(diag.String(), "example.com/x") {
		t.Errorf("the message does not name the module: %q", diag.String())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the file exists or cannot be read: %v", err)
	}
}

func TestCheck(t *testing.T) {
	gen := func() ([]byte, error) { return []byte("one\ntwo\n"), nil }
	check := func(path string) (int, string) {
		var out, diag bytes.Buffer
		code := run([]string{"--check"}, path, gen, &out, &diag)
		return code, out.String() + diag.String()
	}
	path := filepath.Join(t.TempDir(), outName)

	if code, msg := check(path); code != 0 || !strings.Contains(msg, "skipped") {
		t.Errorf("missing file: code %d, message %q", code, msg)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("--check wrote the file: %v", err)
	}

	var out, diag bytes.Buffer
	if code := run(nil, path, gen, &out, &diag); code != 0 {
		t.Fatalf("write: code %d, %s", code, diag.String())
	}
	if code, msg := check(path); code != 0 {
		t.Errorf("fresh file: code %d, message %q", code, msg)
	}

	if err := os.WriteFile(path, []byte("one\r\ntwo\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, msg := check(path); code != 0 {
		t.Errorf("CRLF checkout: code %d, message %q", code, msg)
	}

	if err := os.WriteFile(path, []byte("one\nchanged\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _ := check(path); code == 0 {
		t.Error("a changed file passed")
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "one\nchanged\n" {
		t.Errorf("--check changed the file: %q, %v", got, err)
	}
}

// The committed file matches the modules of today. Until a person has created it, the tool
// reports that the check is skipped and the test passes.
func TestCheckCommittedFile(t *testing.T) {
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	gen := func() ([]byte, error) { return generate(root) }
	var out, diag bytes.Buffer
	code := run([]string{"--check"}, filepath.Join(root, outName), gen, &out, &diag)
	t.Log(out.String())
	if code != 0 {
		t.Errorf("--check: code %d: %s", code, diag.String())
	}
}

func TestF37_theLicenceOfGoIsFoundInBothLayouts(t *testing.T) {
	write := func(path, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	write(filepath.Join(dir, "normal", "go", "LICENSE"), "inside")
	write(filepath.Join(dir, "brew", "LICENSE"), "above")
	write(filepath.Join(dir, "brew", "libexec", "VERSION"), "go")
	write(filepath.Join(dir, "other", "LICENSE"), "of something else")
	write(filepath.Join(dir, "other", "go", "VERSION"), "go")

	for root, want := range map[string]string{"normal/go": "inside", "brew/libexec": "above"} {
		got, err := goLicence(filepath.Join(dir, filepath.FromSlash(root)))
		if err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", root, got, err, want)
		}
	}
	if got, err := goLicence(filepath.Join(dir, "other", "go")); err == nil {
		t.Errorf("took a licence that may belong to something else: %q", got)
	}
}
