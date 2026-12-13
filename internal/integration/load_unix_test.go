//go:build !windows

package integration_test

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/fstest"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24 AC4 (slice S52a): the loader never follows a symlink out of the integrations
// directory, whether the link is the integration folder or its manifest file.
func TestF24_A4_loaderNeverFollowsSymlinksOutOfTheDirectory(t *testing.T) {
	data := t.TempDir()
	outside := t.TempDir()

	// A folder that is a link to a folder outside, holding a valid manifest for its name.
	if err := os.MkdirAll(filepath.Join(outside, "linkeddir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "linkeddir", "integration.json"), forID(t, "linkeddir", "Linked Dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(data, "integrations")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "linkeddir"), filepath.Join(root, "linkeddir")); err != nil {
		t.Fatal(err)
	}

	// A real folder whose manifest file is a link to a valid manifest outside.
	if err := os.WriteFile(filepath.Join(outside, "target.json"), forID(t, "linkedfile", "Linked File"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "linkedfile"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "target.json"), filepath.Join(root, "linkedfile", "integration.json")); err != nil {
		t.Fatal(err)
	}

	writeData(t, data, "realone", forID(t, "realone", "Real One"))
	capture := testkit.NewSecrets().NewCapture()

	got := integration.Load(fstest.MapFS{}, data, capture.Logger())

	if want := []string{"realone"}; !slices.Equal(idsOf(got), want) {
		t.Fatalf("loaded %v, want %v: a symlink led out of the directory", idsOf(got), want)
	}
	for _, id := range []string{"linkeddir", "linkedfile"} {
		if len(logLines(capture.Text(), id)) == 0 {
			t.Errorf("the skipped link %s is not logged:\n%s", id, capture.Text())
		}
	}
}
