package release

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
)

// entry is one archive member; kind is a tar type flag (also mapped onto zip modes).
type entry struct {
	name string
	body []byte
	kind byte
	mode int64
	link string
}

func reg(name, body string) entry {
	return entry{name: name, body: []byte(body), kind: tar.TypeReg, mode: 0o755}
}

// binNames are the two expected top-level names for goos, built from the brand constants.
func binNames(goos string) (cli, daemon string) {
	if goos == "windows" {
		return brand.CLIBinary + ".exe", brand.DaemonBinary + ".exe"
	}
	return brand.CLIBinary, brand.DaemonBinary
}

func goodEntries(goos string) []entry {
	cli, daemon := binNames(goos)
	return []entry{reg(cli, "cli binary bytes"), reg(daemon, "daemon binary bytes")}
}

func makeTarGz(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Typeflag: e.kind, Mode: e.mode, Linkname: e.link}
		if e.kind == tar.TypeReg {
			h.Size = int64(len(e.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("tar header %q: %v", e.name, err)
		}
		if e.kind == tar.TypeReg {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatalf("tar body %q: %v", e.name, err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func makeZip(t *testing.T, entries []entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		perm := os.FileMode(e.mode) & os.ModePerm
		body := e.body
		switch e.kind {
		case tar.TypeReg:
			h.SetMode(perm)
		case tar.TypeSymlink:
			h.SetMode(os.ModeSymlink | 0o777)
			body = []byte(e.link)
		case tar.TypeDir:
			h.SetMode(os.ModeDir | 0o755)
			body = nil
		case tar.TypeChar:
			h.SetMode(os.ModeDevice | os.ModeCharDevice | 0o644)
			body = nil
		default:
			t.Fatalf("zip helper: unsupported kind %q", e.kind)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatalf("zip header %q: %v", e.name, err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatalf("zip body %q: %v", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// makeArchive builds the format that goos uses.
func makeArchive(t *testing.T, goos string, entries []entry) []byte {
	if goos == "windows" {
		return makeZip(t, entries)
	}
	return makeTarGz(t, entries)
}

// layout is root/out/dest; anything written outside dest shows up in root or root/out.
func layout(t *testing.T) (root, dest string) {
	t.Helper()
	root = t.TempDir()
	dest = filepath.Join(root, "out", "dest")
	if err := os.MkdirAll(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	return root, dest
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	des, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var names []string
	for _, de := range des {
		names = append(names, de.Name())
	}
	return names
}

// assertNothingWritten: dest still exists and is empty, nothing appeared beside or above it.
func assertNothingWritten(t *testing.T, root, dest string) {
	t.Helper()
	if got := dirNames(t, dest); len(got) != 0 {
		t.Errorf("partial extraction left in dest: %v", got)
	}
	if got := dirNames(t, filepath.Join(root, "out")); len(got) != 1 || got[0] != "dest" {
		t.Errorf("written beside dest: %v", got)
	}
	if got := dirNames(t, root); len(got) != 1 || got[0] != "out" {
		t.Errorf("written above dest: %v", got)
	}
}

func assertExtracted(t *testing.T, goos, dest string, entries []entry) {
	t.Helper()
	cli, daemon := binNames(goos)
	got := dirNames(t, dest)
	if len(got) != 2 {
		t.Fatalf("dest holds %v, want exactly %q and %q", got, cli, daemon)
	}
	for _, e := range entries {
		fi, err := os.Lstat(filepath.Join(dest, e.name))
		if err != nil {
			t.Fatalf("missing %q: %v", e.name, err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("%q is not a regular file: %v", e.name, fi.Mode())
		}
		b, err := os.ReadFile(filepath.Join(dest, e.name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(b, e.body) {
			t.Errorf("%q content differs from the archive", e.name)
		}
	}
}

var allOS = []string{"linux", "darwin", "windows"}

// wantRefusal fails unless err is a real refusal (an unimplemented stub does not count).
func wantRefusal(t *testing.T, err error, what string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: accepted, want a refusal", what)
	}
	if strings.Contains(err.Error(), "not implemented") {
		t.Fatalf("%s: %v", what, err)
	}
}

func TestF05_A3_extractGoodArchiveBothFormatsFromAnyHost(t *testing.T) {
	for _, goos := range allOS {
		t.Run(goos, func(t *testing.T) {
			_, dest := layout(t)
			entries := goodEntries(goos)
			if err := Extract(goos, makeArchive(t, goos, entries), dest); err != nil {
				t.Fatalf("Extract(%s): %v", goos, err)
			}
			assertExtracted(t, goos, dest, entries)
		})
	}
}

func TestF05_A3_zipSlipAndSymlinkEntriesRejected(t *testing.T) {
	for _, goos := range allOS {
		cli, daemon := binNames(goos)
		cases := []struct {
			name    string
			entries []entry
			tarOnly bool
		}{
			{"parent traversal", []entry{reg(cli, "a"), reg("../"+daemon, "b")}, false},
			{"deep traversal", []entry{reg(cli, "a"), reg("../../"+daemon, "b")}, false},
			{"traversal through a subdir", []entry{reg(cli, "a"), reg("x/../../"+daemon, "b")}, false},
			{"absolute path", []entry{reg(cli, "a"), reg("/"+daemon, "b")}, false},
			{"backslash traversal", []entry{reg(cli, "a"), reg(`..\`+daemon, "b")}, false},
			{"nested file", []entry{reg(cli, "a"), reg("bin/"+daemon, "b")}, false},
			{"symlink entry", []entry{reg(cli, "a"), {name: daemon, kind: tar.TypeSymlink, link: "/etc/passwd"}}, false},
			{"symlink then write through it", []entry{{name: cli, kind: tar.TypeSymlink, link: "../.."}, reg(cli+"/"+daemon, "b")}, false},
			{"hardlink entry", []entry{reg(cli, "a"), {name: daemon, kind: tar.TypeLink, link: cli}}, true},
			{"hardlink outside", []entry{reg(cli, "a"), {name: daemon, kind: tar.TypeLink, link: "../../../etc/passwd"}}, true},
			{"char device", []entry{reg(cli, "a"), {name: daemon, kind: tar.TypeChar, mode: 0o644}}, false},
			{"fifo", []entry{reg(cli, "a"), {name: daemon, kind: tar.TypeFifo, mode: 0o644}}, true},
		}
		for _, c := range cases {
			if c.tarOnly && goos == "windows" {
				continue
			}
			t.Run(goos+"/"+c.name, func(t *testing.T) {
				root, dest := layout(t)
				err := Extract(goos, makeArchive(t, goos, c.entries), dest)
				wantRefusal(t, err, c.name)
				assertNothingWritten(t, root, dest)
			})
		}
	}
}

func TestF05_A3_extraMissingDuplicateOrWrongNamedEntriesRejected(t *testing.T) {
	for _, goos := range allOS {
		cli, daemon := binNames(goos)
		otherCLI, otherDaemon := binNames("linux")
		if goos != "windows" {
			otherCLI, otherDaemon = binNames("windows")
		}
		cases := []struct {
			name    string
			entries []entry
		}{
			{"extra file", []entry{reg(cli, "a"), reg(daemon, "b"), reg("README", "c")}},
			{"directory entry", []entry{{name: "bin/", kind: tar.TypeDir, mode: 0o755}, reg(cli, "a"), reg(daemon, "b")}},
			{"missing daemon", []entry{reg(cli, "a")}},
			{"missing cli", []entry{reg(daemon, "b")}},
			{"empty archive", nil},
			{"duplicate cli overwrites", []entry{reg(cli, "a"), reg(daemon, "b"), reg(cli, "evil")}},
			{"case variant instead of daemon", []entry{reg(cli, "a"), reg(strings.ToUpper(cli), "b")}},
			{"names of the other OS", []entry{reg(otherCLI, "a"), reg(otherDaemon, "b")}},
			{"dot-prefixed names", []entry{reg("."+cli, "a"), reg("."+daemon, "b")}},
		}
		for _, c := range cases {
			t.Run(goos+"/"+c.name, func(t *testing.T) {
				root, dest := layout(t)
				err := Extract(goos, makeArchive(t, goos, c.entries), dest)
				wantRefusal(t, err, c.name)
				assertNothingWritten(t, root, dest)
			})
		}
	}
}

func TestF05_A3_wrongFormatTruncatedOrGarbageArchiveRejected(t *testing.T) {
	for _, goos := range allOS {
		good := makeArchive(t, goos, goodEntries(goos))
		otherFormat := makeTarGz(t, goodEntries(goos))
		if goos != "windows" {
			otherFormat = makeZip(t, goodEntries(goos))
		}
		cases := map[string][]byte{
			"other format": otherFormat,
			"truncated":    good[:len(good)*2/3],
			"garbage":      []byte("this is not an archive at all"),
			"empty input":  nil,
		}
		for name, archive := range cases {
			t.Run(goos+"/"+name, func(t *testing.T) {
				root, dest := layout(t)
				err := Extract(goos, archive, dest)
				wantRefusal(t, err, name)
				assertNothingWritten(t, root, dest)
			})
		}
	}
}

func TestF05_A3_oversizeEntryRejected(t *testing.T) {
	old := maxFileSize
	maxFileSize = 1024
	t.Cleanup(func() { maxFileSize = old })

	big := strings.Repeat("\x00", 1025)
	for _, goos := range allOS {
		cli, daemon := binNames(goos)
		t.Run(goos+"/over the cap", func(t *testing.T) {
			root, dest := layout(t)
			err := Extract(goos, makeArchive(t, goos, []entry{reg(cli, "a"), reg(daemon, big)}), dest)
			wantRefusal(t, err, "entry over the size cap")
			assertNothingWritten(t, root, dest)
		})
		t.Run(goos+"/at the cap", func(t *testing.T) {
			_, dest := layout(t)
			entries := []entry{reg(cli, "a"), reg(daemon, big[:1024])}
			if err := Extract(goos, makeArchive(t, goos, entries), dest); err != nil {
				t.Fatalf("entry exactly at the cap refused: %v", err)
			}
			assertExtracted(t, goos, dest, entries)
		})
	}

	// Zip bomb: the header understates the size; the inflated data is far over the cap.
	t.Run("windows/zip header lies about size", func(t *testing.T) {
		cli, daemon := binNames("windows")
		bomb := bytes.Repeat([]byte{0}, 64<<10)
		var deflated bytes.Buffer
		fw, err := flate.NewWriter(&deflated, flate.BestCompression)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fw.Write(bomb); err != nil {
			t.Fatal(err)
		}
		if err := fw.Close(); err != nil {
			t.Fatal(err)
		}
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create(cli)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte("a")); err != nil {
			t.Fatal(err)
		}
		h := &zip.FileHeader{
			Name: daemon, Method: zip.Deflate, CRC32: crc32.ChecksumIEEE(bomb),
			CompressedSize64: uint64(deflated.Len()), UncompressedSize64: 100,
		}
		h.SetMode(0o755)
		rw, err := zw.CreateRaw(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rw.Write(deflated.Bytes()); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		root, dest := layout(t)
		err = Extract("windows", buf.Bytes(), dest)
		wantRefusal(t, err, "zip bomb")
		assertNothingWritten(t, root, dest)
	})
}

func TestF05_A3_extractRefusesNonEmptyDestAndNeverOverwrites(t *testing.T) {
	for _, goos := range allOS {
		t.Run(goos, func(t *testing.T) {
			dest := t.TempDir()
			cli, _ := binNames(goos)
			keep := filepath.Join(dest, cli)
			if err := os.WriteFile(keep, []byte("existing"), 0o600); err != nil {
				t.Fatal(err)
			}
			err := Extract(goos, makeArchive(t, goos, goodEntries(goos)), dest)
			wantRefusal(t, err, "non-empty dest")
			if got := dirNames(t, dest); len(got) != 1 || got[0] != cli {
				t.Errorf("dest changed: %v", got)
			}
			if b, _ := os.ReadFile(keep); string(b) != "existing" {
				t.Errorf("existing file overwritten")
			}
		})
	}
}
