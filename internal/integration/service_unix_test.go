//go:build !windows

package integration_test

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/rpc"
)

// F-24 (slice S57), security: local manifests can run arbitrary commands, which is
// acceptable only because <data>/integrations is writable by the OS user alone. The loader
// refuses a manifest directory that is group or world writable.

func loadedIDs(f *s57) []string {
	var ids []string
	for _, m := range integration.Load(f.emb, f.data, f.log) {
		ids = append(ids, m.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestF24_A1_loaderRefusesGroupOrWorldWritableManifestFolder(t *testing.T) {
	f := newS57(t, map[string]string{
		"okdir": s57Doc("okdir", "Fine", ""),
		"gw":    s57Doc("gw", "Group Writable", ""),
		"ow":    s57Doc("ow", "World Writable", ""),
		"rx":    s57Doc("rx", "Readable", ""),
	})
	chmod := func(id string, mode os.FileMode) {
		if err := os.Chmod(filepath.Join(f.localDir(), id), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod("gw", 0o775)
	chmod("ow", 0o757)
	chmod("rx", 0o755) // readable by others is fine: only write access is the danger
	f.logs.reset()
	if got, want := loadedIDs(f), []string{"embtool", "okdir", "rx"}; !slices.Equal(got, want) {
		t.Fatalf("loaded %v, want %v (group and world writable folders refused)", got, want)
	}
	log := f.logs.String()
	for _, id := range []string{"gw", "ow"} {
		if !strings.Contains(log, filepath.Join(f.localDir(), id)) {
			t.Fatalf("no log line names the refused folder %s:\n%s", id, log)
		}
	}
}

func TestF24_A1_loaderRefusesGroupOrWorldWritableIntegrationsDirectory(t *testing.T) {
	for _, mode := range []os.FileMode{0o770, 0o707, 0o777} {
		f := newS57(t, map[string]string{"local": s57Doc("local", "Local", "")})
		if err := os.Chmod(f.localDir(), mode); err != nil {
			t.Fatal(err)
		}
		f.logs.reset()
		if got := loadedIDs(f); !slices.Equal(got, []string{"embtool"}) {
			t.Fatalf("mode %o: loaded %v, want only the embedded manifest", mode, got)
		}
		if strings.TrimSpace(f.logs.String()) == "" {
			t.Fatalf("mode %o: the refusal is not logged", mode)
		}
	}
}

// The reload path applies the same rule: a manifest folder made group writable after start
// is gone from the list at the next reload, and the member's row of it is dropped.
func TestF24_A1_reloadRefusesFolderThatBecameGroupWritable(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	p := f.principal(rpc.RoleMember)
	if rows := f.rowsOf(p, "tool"); len(rows) != 1 {
		t.Fatalf("rows of tool before = %d, want 1", len(rows))
	}
	if err := os.Chmod(filepath.Join(f.localDir(), "tool"), 0o775); err != nil {
		t.Fatal(err)
	}
	f.reload()
	if rows := f.rowsOf(p, "tool"); len(rows) != 0 {
		t.Fatalf("a group-writable manifest folder is still listed after reload: %+v", rows)
	}
}

// connect.start and install create the member home owner-only (it holds the tool config).
func TestF24_A3_memberHomeIsCreatedOwnerOnly(t *testing.T) {
	f := newS57(t, map[string]string{"tool": s57Doc("tool", "Tool", "")})
	p := f.principal(rpc.RoleMember)
	s57Terminal(t, f.call(p, "integration.connect.start", `{"id":"tool","method":"interactive"}`))
	st, err := os.Stat(filepath.Join(f.data, "members", p.member))
	if err != nil {
		t.Fatalf("member home: %v", err)
	}
	if st.Mode().Perm() != 0o700 {
		t.Fatalf("member home mode %o, want 700", st.Mode().Perm())
	}
}
