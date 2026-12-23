package daemon_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/ctl"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/identity"
	"github.com/shipafk/shipafk/internal/pairing"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/transport/client"
)

// S37 (F-06 AC1, CLI half): `<cli> pair` end to end. A started daemon (core, member, ctl
// and the pair module of wire_pair.go at daemon.OrderPair, plus the loopback listener)
// under a short temp HOME, so the CLI finds the control socket exactly as in production.
// The test runs the real CLI, parses its output back (scheme, token, both keys, name,
// relay, fingerprint), pairs the Go reference client with the printed values, and checks
// member.list. The pairing secret appears only in the CLI output, once.

const pairServerName = "Büro Mac & co+1"

// moduleAt is the one module registered at order.
func moduleAt(t *testing.T, order int, what string) daemon.Module {
	t.Helper()
	var found []daemon.Module
	for _, m := range daemon.Registered() {
		if m.Order == order {
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d modules registered at order %d, want exactly 1 (%s)", len(found), order, what)
	}
	return found[0]
}

type pairCLIRig struct {
	*coreRun
	home string
}

// shortHome is a fresh short HOME: macOS holds only 103 bytes of socket path.
func shortHome(t *testing.T) string {
	t.Helper()
	root := "/tmp"
	if runtime.GOOS == "windows" {
		root = ""
	}
	home, err := os.MkdirTemp(root, "pair")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	return home
}

func startPairCLI(t *testing.T) *pairCLIRig {
	t.Helper()
	useMasterKey(t, newMasterKey(t))
	home := shortHome(t)
	for k, v := range map[string]string{"HOME": home, "USERPROFILE": home, "XDG_DATA_HOME": "", "LOCALAPPDATA": ""} {
		t.Setenv(k, v)
	}
	l := platform.Paths(runtime.GOOS, os.Getenv, home)
	if err := os.MkdirAll(l.Data, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &coreRun{t: t, l: l, served: make(chan error, 64)}
	stop := startDaemon(t, coreOpts(l), []daemon.Module{
		coreModule(t), auditModule(t), memberModule(t),
		moduleAt(t, daemon.OrderCtl, "the ctl module of wire_ctl.go"),
		moduleAt(t, daemon.OrderPair, "the pair module of wire_pair.go"),
		r.listener(),
	})
	var once sync.Once
	var stopErr error
	r.stop = func() error {
		once.Do(func() { stopErr = stop() })
		return stopErr
	}
	t.Cleanup(func() { _ = r.stop() })
	// The relay in the pairing string is the configured one (read at call time): the
	// loopback listener, so the client dials exactly what the CLI printed.
	cfg, err := json.Marshal(map[string]string{"relay_url": r.url})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	r.setName(pairServerName)
	return &pairCLIRig{coreRun: r, home: home}
}

func (r *coreRun) setName(name string) {
	r.exec(`DELETE FROM meta WHERE key = 'server_name'`)
	r.exec(`INSERT INTO meta (key, value) VALUES ('server_name', ?)`, name)
}

// pairOut is one `<cli> pair` run.
type pairOut struct {
	code           int
	stdout, stderr string
}

func runPairCLI(args ...string) pairOut {
	var o, e bytes.Buffer
	code := cli.Main(append([]string{"pair"}, args...), &o, &e)
	return pairOut{code, o.String(), e.String()}
}

// printed is what the test reads back from the output.
type printed struct {
	uri              string
	info             pairing.Info
	out              pairOut
	inviteID, secret string
}

func (r *pairCLIRig) pair(t *testing.T) printed {
	t.Helper()
	out := runPairCLI()
	if out.code != 0 {
		t.Fatalf("pair exited %d; stderr: %s", out.code, out.stderr)
	}
	var uris []string
	for _, f := range strings.Fields(out.stdout) {
		if strings.HasPrefix(f, brand.URLScheme+"://pair?") {
			uris = append(uris, f)
		}
	}
	if len(uris) != 1 {
		t.Fatalf("pair printed %d pairing strings, want exactly 1", len(uris))
	}
	info, err := pairing.Parse(uris[0])
	if err != nil {
		t.Fatalf("the printed pairing string does not parse: %v", err)
	}
	p := printed{uri: uris[0], info: info, out: out}
	p.inviteID, p.secret, _ = strings.Cut(info.Token, ".")
	if p.secret == "" {
		t.Fatal("the printed token has no secret part")
	}
	if n := strings.Count(out.stdout, p.secret); n != 1 {
		t.Errorf("the pairing secret appears %d times in the output, want once (in the string)", n)
	}
	if strings.Contains(out.stderr, p.secret) {
		t.Error("the pairing secret appears on stderr")
	}
	return p
}

// dialPrinted runs the pairing handshake with only what the CLI printed: the relay URL
// plus the SPEC 6.1 path, the Noise key, the server_id derived from the sign key, and
// the token.
func (r *pairCLIRig) dialPrinted(t *testing.T, p printed) (*pairApp, error) {
	t.Helper()
	if len(p.info.Relays) == 0 {
		t.Fatal("the printed pairing string carries no relay")
	}
	sid := identity.ServerID(ed25519.PublicKey(p.info.Sign))
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	key := coreDeviceKey(t)
	c, err := client.Dial(ctx, client.Config{
		URL: p.info.Relays[0] + "/v1/client/" + sid, Static: key, ServerStatic: p.info.Noise, ServerID: sid,
		PairToken: p.info.Token, AppVersion: "1.0.0", Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = c.Close() })
	return &pairApp{c: c, key: key, sign: p256SPKI(t), proof: p256SPKI(t)}, nil
}

func (r *pairCLIRig) mustPairPrinted(t *testing.T, p printed) (*pairApp, pairResult) {
	t.Helper()
	a, err := r.dialPrinted(t, p)
	if err != nil {
		t.Fatalf("pairing handshake with the printed values: %v", err)
	}
	return a, a.mustComplete(t, nil)
}

// assertNoSecretAtRest fails if secret is in any file under the temp HOME: database,
// WAL, log, config.
func (r *pairCLIRig) assertNoSecretAtRest(t *testing.T, secret string) {
	t.Helper()
	err := filepath.WalkDir(r.home, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(b, []byte(secret)) {
			t.Errorf("the pairing secret is stored in %s", filepath.Base(path))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func (r *pairCLIRig) unusedOwnerInvites(t *testing.T) int {
	t.Helper()
	var n int
	if err := r.db.QueryRow(`SELECT count(*) FROM invites WHERE kind = 'owner' AND used_at IS NULL`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestF06_A1_freshServerPairThenMemberListOneOwnerOneDevice(t *testing.T) {
	r := startPairCLI(t)
	p := r.pair(t)

	i := p.info
	if !strings.HasPrefix(p.uri, brand.URLScheme+"://pair?token=") {
		t.Errorf("printed string does not start with the brand scheme and the token")
	}
	if !bytes.Equal(i.Noise, r.srv.NoisePublic()) || !bytes.Equal(i.Sign, r.srv.SignPublic()) {
		t.Error("the printed keys are not the server's Noise and Ed25519 public keys")
	}
	if identity.ServerID(ed25519.PublicKey(i.Sign)) != r.srv.ID() {
		t.Error("the server_id derived from the printed sign key is not the server's")
	}
	if i.Name != pairServerName {
		t.Errorf("printed name %q, want %q", i.Name, pairServerName)
	}
	if len(i.Relays) != 1 || i.Relays[0] != r.url || i.Direct != "" {
		t.Errorf("printed relays %q direct %q, want the configured relay only", i.Relays, i.Direct)
	}
	// The rendering itself is decoded against the rsc.io/qr matrix in internal/pairing.
	text, err := pairing.QR(p.uri)
	if err != nil {
		t.Fatalf("QR of the printed string: %v", err)
	}
	if !strings.Contains(p.out.stdout, strings.TrimSuffix(text, "\n")) {
		t.Error("the output does not hold the terminal QR code of the printed string")
	}

	a, res := r.mustPairPrinted(t, p)
	if res.Role != "owner" {
		t.Errorf("first pairing gave role %q, want owner", res.Role)
	}
	h := mustHello(t, a.c, "as the new owner device on the pairing connection")
	if h.Member.ID != res.MemberID || h.Member.Role != "owner" {
		t.Errorf("hello as member %s role %q, want the owner %s", h.Member.ID, h.Member.Role, res.MemberID)
	}
	ms := membersOf(t, a.c)
	if len(ms) != 1 || ms[res.MemberID].Role != "owner" || ms[res.MemberID].Devices != 1 {
		t.Errorf("member.list %+v, want one owner with one device", ms)
	}
	if _, err := r.dialPrinted(t, p); err == nil {
		t.Error("the used token opened a second pairing connection, want it refused")
	}
	r.assertNoSecretAtRest(t, p.secret)
}

func TestF06_A1_cliOutputContainsFirst8CharsOfServerId(t *testing.T) {
	r := startPairCLI(t)
	p := r.pair(t)
	fp := r.srv.ID()[:8]
	if !strings.HasPrefix(fp, "srv_") || identity.Fingerprint(r.srv.ID()) != fp {
		t.Fatalf("fingerprint %q is not srv_ plus 4 characters", fp)
	}
	if !strings.Contains(strings.ReplaceAll(p.out.stdout, p.uri, ""), fp) {
		t.Errorf("the output does not show the fingerprint %s beside the string", fp)
	}
	if strings.Contains(p.out.stdout, r.srv.ID()) {
		t.Errorf("the output shows the whole server_id, want only its first 8 characters")
	}
}

func TestF06_A1_cliOutputShowsTheExpiry5MinutesAhead(t *testing.T) {
	r := startPairCLI(t)
	before := time.Now()
	p := r.pair(t)
	var ms int64
	if err := r.db.QueryRow(`SELECT expires_at FROM invites WHERE id = ?`, p.inviteID).Scan(&ms); err != nil {
		t.Fatalf("invite row of the printed token: %v", err)
	}
	exp := time.UnixMilli(ms)
	if d := exp.Sub(before); d < 5*time.Minute-time.Second || d > 5*time.Minute+wait {
		t.Errorf("the printed invite expires %v after the run started, want 5 minutes", d)
	}
	out := p.out.stdout
	if !strings.Contains(out, exp.Local().Format("15:04")) && !strings.Contains(out, exp.UTC().Format("15:04")) &&
		!strings.Contains(out, "5 min") {
		t.Errorf("the output does not show the expiry (%s local, or 5 minutes)", exp.Local().Format("15:04"))
	}
}

func TestF06_A1_secondPairBeforeUseReplacesTheFirst(t *testing.T) {
	r := startPairCLI(t)
	first := r.pair(t)
	second := r.pair(t)
	if first.info.Token == second.info.Token {
		t.Fatal("the second pair printed the same token")
	}
	if n := r.unusedOwnerInvites(t); n != 1 {
		t.Errorf("%d unused owner invites after two pairs, want 1 (replaced)", n)
	}
	if _, err := r.dialPrinted(t, first); err == nil {
		t.Error("the replaced first token opened a pairing connection, want it refused")
	}
	_, res := r.mustPairPrinted(t, second)
	if res.Role != "owner" {
		t.Errorf("pairing with the second token gave role %q, want owner", res.Role)
	}
}

func TestF06_A1_pairAfterOwnerExistsAddsADeviceToTheOwner(t *testing.T) {
	r := startPairCLI(t)
	a, owner := r.mustPairPrinted(t, r.pair(t))
	p := r.pair(t)
	b, res := r.mustPairPrinted(t, p)
	if res.MemberID != owner.MemberID || res.Role != "owner" {
		t.Errorf("second pairing joined member %s role %q, want the owner %s", res.MemberID, res.Role, owner.MemberID)
	}
	mustHello(t, b.c, "as the owner's second device")
	ms := membersOf(t, a.c)
	if len(ms) != 1 || ms[owner.MemberID].Devices != 2 {
		t.Errorf("member.list %+v, want one owner with two devices", ms)
	}
	r.assertNoSecretAtRest(t, p.secret)
}

func TestF06_A1_ctlPairInviteReturnsTheInvitation(t *testing.T) {
	r := startPairCLI(t)
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	before := time.Now()
	var inv pairing.Invitation
	if err := ctl.Call(ctx, r.l.Ctl, "pair.invite", nil, &inv); err != nil {
		t.Fatalf("ctl pair.invite: %v", err)
	}
	if inv.Kind != "owner" || inv.Fingerprint != r.srv.ID()[:8] {
		t.Errorf("pair.invite kind %q fingerprint %q, want owner and %s", inv.Kind, inv.Fingerprint, r.srv.ID()[:8])
	}
	if d := inv.ExpiresAt.Sub(before); d < 5*time.Minute-time.Second || d > 5*time.Minute+wait {
		t.Errorf("pair.invite expires %v ahead, want 5 minutes", d)
	}
	if _, err := pairing.Parse(inv.URI); err != nil {
		t.Errorf("pair.invite uri does not parse: %v", err)
	}
}

func TestF06_A1_pairRefusesAStringOver1024Bytes(t *testing.T) {
	r := startPairCLI(t)
	r.setName(strings.Repeat("a", 1100))
	out := runPairCLI()
	if out.code == 0 {
		t.Fatal("pair exited 0 with a server name that makes the string longer than 1,024 bytes")
	}
	if strings.Contains(out.stdout+out.stderr, brand.URLScheme+"://") {
		t.Error("pair printed a pairing string although it is over the limit")
	}
}

func TestF06_A1_pairNeverLogsTheToken(t *testing.T) {
	r := startPairCLI(t)
	p := r.pair(t)
	r.mustPairPrinted(t, p)
	if err := r.stop(); err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	b, err := os.ReadFile(r.l.Log)
	if err != nil {
		t.Fatalf("daemon log: %v", err)
	}
	for what, s := range map[string]string{"token secret": p.secret, "pairing string": p.uri} {
		if bytes.Contains(b, []byte(s)) {
			t.Errorf("the daemon log holds the %s", what)
		}
	}
	r.assertNoSecretAtRest(t, p.secret)
}
