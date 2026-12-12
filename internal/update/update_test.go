package update_test

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/clock"
	"github.com/shipafk/shipafk/internal/config"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/release"
	"github.com/shipafk/shipafk/internal/update"
)

const (
	oldVersion = "1.2.0"
	newVersion = "1.3.0"
	newTag     = "v" + newVersion
)

func binNames() (cli, daemon string) {
	cli, daemon = brand.CLIBinary, brand.DaemonBinary
	if runtime.GOOS == "windows" {
		cli, daemon = cli+".exe", daemon+".exe"
	}
	return cli, daemon
}

// The fake binaries carry their version, so the fake service can tell which one it runs.
func cliBody(v string) []byte    { return []byte("cli " + v + "\n") }
func daemonBody(v string) []byte { return []byte("daemon " + v + "\n") }

func archiveName(t *testing.T) string {
	t.Helper()
	name, err := release.ArchiveName(runtime.GOOS, runtime.GOARCH)
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// makeArchive packs both binaries in this host's release format (zip on Windows, tar.gz elsewhere).
func makeArchive(t *testing.T, cli, daemon []byte) []byte {
	t.Helper()
	cliName, daemonName := binNames()
	files := []struct {
		name string
		body []byte
	}{{cliName, cli}, {daemonName, daemon}}
	var buf bytes.Buffer
	if runtime.GOOS == "windows" {
		zw := zip.NewWriter(&buf)
		for _, f := range files {
			h := &zip.FileHeader{Name: f.name, Method: zip.Deflate}
			h.SetMode(0o755)
			w, err := zw.CreateHeader(h)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write(f.body); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Typeflag: tar.TypeReg, Mode: 0o755, Size: int64(len(f.body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(f.body); err != nil {
			t.Fatal(err)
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

// newKey makes a throwaway release key at run time (never a committed key).
func newKey(t *testing.T) (string, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(pub), priv
}

// published is what one release tag serves: the archive, SHA256SUMS and its signature.
type published struct {
	tag                string
	archive, sums, sig []byte
}

func signed(t *testing.T, priv ed25519.PrivateKey, tag string, cli, daemon []byte) published {
	t.Helper()
	archive := makeArchive(t, cli, daemon)
	sum := sha256.Sum256(archive)
	sums := []byte(hex.EncodeToString(sum[:]) + "  " + archiveName(t) + "\n")
	return published{tag: tag, archive: archive, sums: sums, sig: ed25519.Sign(priv, sums)}
}

// host is the release host: an httptest server reached through a transport that records
// every original URL and answers by its path, so nothing leaves the machine.
type host struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []string
	body map[string][]byte // URL path -> body; a missing path answers 404
}

func newHost(t *testing.T) *host {
	t.Helper()
	h := &host{body: map[string][]byte{}}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		b, ok := h.body[r.URL.Path]
		h.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

func (h *host) RoundTrip(r *http.Request) (*http.Response, error) {
	h.mu.Lock()
	h.reqs = append(h.reqs, r.URL.String())
	h.mu.Unlock()
	target, err := url.Parse(h.srv.URL)
	if err != nil {
		return nil, err
	}
	out := r.Clone(r.Context())
	out.URL.Scheme, out.URL.Host, out.Host = target.Scheme, target.Host, ""
	return h.srv.Client().Transport.RoundTrip(out)
}

func (h *host) requests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.reqs)
}

func urlPath(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Path
}

func downloadURL(tag, file string) string { return brand.ReleaseDownloadURL + "/" + tag + "/" + file }

// setLatest makes the API answer tag as the latest release.
func (h *host) setLatest(t *testing.T, tag string) {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tag_name": tag, "draft": false, "prerelease": false})
	if err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.body[urlPath(t, brand.ReleaseAPIURL)] = b
	h.mu.Unlock()
}

// publish serves p under its tag and makes it the latest release.
func (h *host) publish(t *testing.T, p published) {
	t.Helper()
	h.setLatest(t, p.tag)
	h.mu.Lock()
	defer h.mu.Unlock()
	for name, b := range map[string][]byte{release.SumsName: p.sums, release.SigName: p.sig, archiveName(t): p.archive} {
		if b != nil {
			h.body[urlPath(t, downloadURL(p.tag, name))] = b
		}
	}
}

// events is the shared call order of the fake parker and the fake service.
type events struct {
	mu   sync.Mutex
	list []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.list = append(e.list, s)
}

func (e *events) all() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.list)
}

type parker struct {
	log *events
	err error
}

func (p *parker) Park(context.Context) (int, error) {
	p.log.add("park")
	return 0, p.err
}

// service wraps the platform fake: a start or restart runs whatever daemon binary is on
// disk at that moment, and health answers with that binary's version.
type service struct {
	*platform.FakeServiceManager
	clk          *clock.Fake
	daemonPath   string
	log          *events
	mu           sync.Mutex
	running      []byte
	started      []time.Time
	failRestarts int           // the next n Restart calls fail
	healthyAfter time.Duration // health answers only this long after the last (re)start
}

func (s *service) launch(op, name string, fn func(string) error) error {
	s.log.add(op)
	s.mu.Lock()
	defer s.mu.Unlock()
	if op == "restart" && s.failRestarts > 0 {
		s.failRestarts--
		s.running = nil
		return errors.New("service manager: restart failed")
	}
	if err := fn(name); err != nil {
		return err
	}
	b, err := os.ReadFile(s.daemonPath)
	if err != nil {
		b = nil
	}
	s.running = b
	s.started = append(s.started, s.clk.Now())
	return nil
}

func (s *service) Restart(name string) error {
	return s.launch("restart", name, s.FakeServiceManager.Restart)
}

func (s *service) Start(name string) error {
	return s.launch("start", name, s.FakeServiceManager.Start)
}

func (s *service) Stop(name string) error {
	s.log.add("stop")
	s.mu.Lock()
	defer s.mu.Unlock()
	s.running = nil
	return s.FakeServiceManager.Stop(name)
}

func (s *service) health(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := strings.CutPrefix(string(s.running), "daemon ")
	if !ok || len(s.started) == 0 || s.clk.Now().Sub(s.started[len(s.started)-1]) < s.healthyAfter {
		return "", errors.New("control socket: no answer")
	}
	return strings.TrimSpace(v), nil
}

func (s *service) runningBody() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.running)
}

func (s *service) startTimes() []time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.started)
}

type fixture struct {
	pub  string
	priv ed25519.PrivateKey
	host *host
	dir  string
	cli  string
	dmn  string
	log  *events
	park *parker
	svc  *service
	clk  *clock.Fake
	u    *update.Updater
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	pub, priv := newKey(t)
	f := &fixture{pub: pub, priv: priv, host: newHost(t), log: &events{}}
	f.dir = filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(f.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cliName, daemonName := binNames()
	f.cli, f.dmn = filepath.Join(f.dir, cliName), filepath.Join(f.dir, daemonName)
	for path, b := range map[string][]byte{f.cli: cliBody(oldVersion), f.dmn: daemonBody(oldVersion)} {
		if err := os.WriteFile(path, b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.clk = clock.NewFake(time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC))
	name := platform.ServiceName(runtime.GOOS)
	f.svc = &service{FakeServiceManager: platform.NewFakeServiceManager(), clk: f.clk, daemonPath: f.dmn, log: f.log}
	if err := f.svc.FakeServiceManager.Install(platform.ServiceSpec{Name: name, Program: f.dmn}); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.FakeServiceManager.Start(name); err != nil {
		t.Fatal(err)
	}
	f.svc.running = daemonBody(oldVersion)
	f.svc.started = []time.Time{f.clk.Now()}
	f.park = &parker{log: f.log}
	f.u = &update.Updater{
		HTTP:        &http.Client{Transport: f.host},
		PublicKey:   pub,
		Current:     oldVersion,
		CLIPath:     f.cli,
		DaemonPath:  f.dmn,
		Service:     f.svc,
		ServiceName: name,
		Parker:      f.park,
		Health:      f.svc.health,
		Clock:       f.clk,
	}
	return f
}

// run calls fn while fake time moves 50 ms per real millisecond, so the 30 s health window
// passes in about a second of real time however the updater waits on its clock.
func (f *fixture) run(t *testing.T, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	limit := time.After(30 * time.Second)
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			f.clk.Advance(50 * time.Millisecond)
		case <-limit:
			t.Fatal("the update did not return within 30 s of real time")
		}
	}
}

// update discovers the latest release and applies it, as an update from S-41 does.
func (f *fixture) update(t *testing.T) (update.Result, error) {
	t.Helper()
	var res update.Result
	var err error
	f.run(t, func() {
		ctx := context.Background()
		var rel update.Release
		if rel, err = f.u.Latest(ctx); err != nil {
			return
		}
		res, err = f.u.Apply(ctx, rel)
	})
	return res, err
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// assertBinaries checks the bytes at the stable CLI and daemon paths, both regular files.
func (f *fixture) assertBinaries(t *testing.T, version string) {
	t.Helper()
	for path, want := range map[string][]byte{f.cli: cliBody(version), f.dmn: daemonBody(version)} {
		fi, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("installed binary %s: %v", filepath.Base(path), err)
		}
		if !fi.Mode().IsRegular() {
			t.Errorf("%s is %v, want a regular file at the same path", filepath.Base(path), fi.Mode())
		}
		if got := readFile(t, path); !bytes.Equal(got, want) {
			t.Errorf("%s holds %q, want %q", filepath.Base(path), got, want)
		}
	}
}

// assertOnlyBinaries checks that no staging directory or partial file is left beside the
// binaries (Windows may keep the renamed-aside .old copies until the next start).
func (f *fixture) assertOnlyBinaries(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		t.Fatal(err)
	}
	cliName, daemonName := binNames()
	allowed := []string{cliName, daemonName}
	if runtime.GOOS == "windows" {
		allowed = append(allowed, cliName+".old", daemonName+".old")
	}
	for _, e := range entries {
		if !slices.Contains(allowed, e.Name()) {
			t.Errorf("left beside the installed binaries: %q", e.Name())
		}
	}
}

// assertUntouched checks a refused update: old bytes in place, nothing left beside them,
// no session parked and the service never stopped or restarted.
func (f *fixture) assertUntouched(t *testing.T) {
	t.Helper()
	f.assertBinaries(t, oldVersion)
	f.assertOnlyBinaries(t)
	if got := f.log.all(); len(got) != 0 {
		t.Errorf("parker and service calls = %v, want none", got)
	}
	if got := f.svc.runningBody(); !bytes.Equal(got, daemonBody(oldVersion)) {
		t.Errorf("running daemon = %q, want the old one still running", got)
	}
}

func wantSignatureCheckFailed(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("a tampered release was installed")
	}
	if !errors.Is(err, release.ErrSignatureCheckFailed) || err.Error() != release.SignatureCheckFailed {
		t.Fatalf("error = %q, want exactly %q", err, release.SignatureCheckFailed)
	}
}

func (f *fixture) assertNoArchiveDownload(t *testing.T) {
	t.Helper()
	for _, r := range f.host.requests() {
		if strings.HasSuffix(r, "/"+archiveName(t)) {
			t.Errorf("archive downloaded: %s", r)
		}
	}
}

func TestF05_A3_tamperedArchiveSignatureCheckFailedOldBinaryKeepsRunning(t *testing.T) {
	f := newFixture(t)
	p := signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion))
	p.archive = slices.Clone(p.archive)
	p.archive[len(p.archive)/2] ^= 0x01
	f.host.publish(t, p)
	_, err := f.update(t)
	wantSignatureCheckFailed(t, err)
	f.assertUntouched(t)
}

func TestF05_A3_tamperedManifest(t *testing.T) {
	f := newFixture(t)
	good := signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion))
	evil := signed(t, f.priv, newTag, cliBody("6.6.6"), daemonBody("6.6.6"))
	// The attacker's archive with a SHA256SUMS listing it, under the genuine signature.
	f.host.publish(t, published{tag: newTag, archive: evil.archive, sums: evil.sums, sig: good.sig})
	_, err := f.update(t)
	wantSignatureCheckFailed(t, err)
	f.assertUntouched(t)
}

func TestF05_A3_tamperedSignature(t *testing.T) {
	f := newFixture(t)
	p := signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion))
	p.sig = slices.Clone(p.sig)
	p.sig[0] ^= 0x80
	f.host.publish(t, p)
	_, err := f.update(t)
	wantSignatureCheckFailed(t, err)
	f.assertUntouched(t)
}

func TestF05_A3_signedWithAnotherKeySignatureCheckFailed(t *testing.T) {
	f := newFixture(t)
	_, other := newKey(t)
	f.host.publish(t, signed(t, other, newTag, cliBody(newVersion), daemonBody(newVersion)))
	_, err := f.update(t)
	wantSignatureCheckFailed(t, err)
	f.assertUntouched(t)
}

func TestF05_A3_missingSignatureOrManifestInstallsNothing(t *testing.T) {
	for _, drop := range []string{"sig", "sums"} {
		t.Run(drop, func(t *testing.T) {
			f := newFixture(t)
			p := signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion))
			if drop == "sig" {
				p.sig = nil
			} else {
				p.sums = nil
			}
			f.host.publish(t, p)
			if _, err := f.update(t); err == nil {
				t.Fatalf("update without %s succeeded", drop)
			}
			missing := map[string]string{"sig": release.SigName, "sums": release.SumsName}[drop]
			if !slices.Contains(f.host.requests(), downloadURL(newTag, missing)) {
				t.Errorf("%s was never requested from brand.ReleaseDownloadURL/<tag>/", missing)
			}
			f.assertUntouched(t)
		})
	}
}

func TestF05_A3_noReleaseKeyRefusesToUpdate(t *testing.T) {
	f := newFixture(t)
	f.u.PublicKey = "" // a development build: product.json has no release_public_key
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	var err error
	f.run(t, func() { _, err = f.u.Apply(context.Background(), update.Release{Tag: newTag}) })
	if err == nil || err.Error() == "" {
		t.Fatalf("Apply without a release key = %v, want a refusal", err)
	}
	f.assertUntouched(t)
}

func TestF05_A2_swapAndRestartWithZeroSessionsNewVersionVisibleInHello(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	res, err := f.update(t)
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	if res.From != oldVersion || res.Parked != 0 {
		t.Errorf("result = %+v, want From %q and Parked 0", res, oldVersion)
	}
	if c, cerr := release.Compare(res.To, newTag); cerr != nil || c != 0 {
		t.Errorf("result To = %q, want the version the restarted daemon reports, %s", res.To, newTag)
	}
	f.assertBinaries(t, newVersion)
	f.assertOnlyBinaries(t)
	if got := f.svc.runningBody(); !bytes.Equal(got, daemonBody(newVersion)) {
		t.Errorf("running daemon = %q, want the new one", got)
	}
	if v, herr := f.svc.health(context.Background()); herr != nil || v != newVersion {
		t.Errorf("daemon reports %q (%v), want %q", v, herr, newVersion)
	}
	log := f.log.all()
	park, restart := slices.Index(log, "park"), slices.Index(log, "restart")
	if park < 0 || restart < 0 || park > restart || len(f.svc.startTimes()) != 2 {
		t.Errorf("calls = %v, want one park, then one service restart", log)
	}
	for _, c := range f.svc.FakeServiceManager.Calls() {
		if c.Name != f.u.ServiceName {
			t.Errorf("service call %+v on another service", c)
		}
	}
	reqs := f.host.requests()
	if len(reqs) == 0 || reqs[0] != brand.ReleaseAPIURL {
		t.Fatalf("requests = %v, want the latest-release lookup at brand.ReleaseAPIURL first", reqs)
	}
	for _, r := range reqs[1:] {
		if !strings.HasPrefix(r, brand.ReleaseDownloadURL+"/"+newTag+"/") {
			t.Errorf("request outside the release host and tag: %s", r)
		}
	}
	for _, name := range []string{release.SumsName, release.SigName, archiveName(t)} {
		if !slices.Contains(reqs, downloadURL(newTag, name)) {
			t.Errorf("%s not fetched from brand.ReleaseDownloadURL/<tag>/", name)
		}
	}
}

// assertRolledBack checks that the old binaries were restored and restarted at least 30 s
// after the new daemon was started.
func (f *fixture) assertRolledBack(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, update.ErrRolledBack) {
		t.Fatalf("error = %v, want ErrRolledBack reported", err)
	}
	f.assertBinaries(t, oldVersion)
	f.assertOnlyBinaries(t)
	if got := f.svc.runningBody(); !bytes.Equal(got, daemonBody(oldVersion)) {
		t.Errorf("running daemon = %q, want the old one restarted", got)
	}
	starts := f.svc.startTimes()
	if len(starts) != 3 {
		t.Fatalf("daemon (re)starts after setup = %d, want 2 (new, then old)", len(starts)-1)
	}
	if gap := starts[2].Sub(starts[1]); gap < 30*time.Second || gap > 45*time.Second {
		t.Errorf("rollback %v after the new daemon started, want after the 30 s health window", gap)
	}
}

func TestF05_A2_newDaemonNotHealthyWithin30sRollsBack(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), []byte("broken\n")))
	_, err := f.update(t)
	f.assertRolledBack(t, err)
}

func TestF05_A2_newDaemonHealthyOnlyAfter31sRollsBack(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	f.svc.healthyAfter = 31 * time.Second
	_, err := f.update(t)
	f.assertRolledBack(t, err)
}

func TestF05_A2_newDaemonHealthyAfter20sKeepsNewBinaries(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	f.svc.healthyAfter = 20 * time.Second
	if _, err := f.update(t); err != nil {
		t.Fatalf("update: %v", err)
	}
	f.assertBinaries(t, newVersion)
	if n := len(f.svc.startTimes()); n != 2 {
		t.Errorf("daemon (re)starts after setup = %d, want 1", n-1)
	}
}

func TestF05_A2_restartFailureRestoresOldBinaries(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	f.svc.failRestarts = 1
	if _, err := f.update(t); err == nil {
		t.Fatal("update succeeded although the service restart failed")
	}
	if !slices.Contains(f.log.all(), "restart") {
		t.Errorf("calls = %v, want the failed service restart", f.log.all())
	}
	f.assertBinaries(t, oldVersion)
	f.assertOnlyBinaries(t)
	if got := f.svc.runningBody(); !bytes.Equal(got, daemonBody(oldVersion)) {
		t.Errorf("running daemon = %q, want the old one restarted", got)
	}
}

func TestF05_A2_parkFailureLeavesOldBinariesAndService(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion)))
	f.park.err = errors.New("park failed")
	if _, err := f.update(t); err == nil {
		t.Fatal("update succeeded although parking failed")
	}
	f.assertBinaries(t, oldVersion)
	f.assertOnlyBinaries(t)
	if got := f.log.all(); !slices.Equal(got, []string{"park"}) {
		t.Errorf("calls = %v, want only the failed park", got)
	}
}

func TestF05_A2_downgradeRefused(t *testing.T) {
	f := newFixture(t)
	f.host.publish(t, signed(t, f.priv, "v1.1.0", cliBody("1.1.0"), daemonBody("1.1.0")))
	_, err := f.update(t)
	if !errors.Is(err, release.ErrDowngrade) {
		t.Fatalf("error = %v, want ErrDowngrade", err)
	}
	f.assertNoArchiveDownload(t)
	f.assertUntouched(t)
}

func TestF05_A2_downloadFailureLeavesOldBinaries(t *testing.T) {
	f := newFixture(t)
	p := signed(t, f.priv, newTag, cliBody(newVersion), daemonBody(newVersion))
	p.archive = nil // 404
	f.host.publish(t, p)
	if _, err := f.update(t); err == nil {
		t.Fatal("update succeeded without an archive")
	}
	if !slices.Contains(f.host.requests(), downloadURL(newTag, archiveName(t))) {
		t.Errorf("archive never requested from brand.ReleaseDownloadURL/<tag>/")
	}
	f.assertUntouched(t)
}

func TestF05_A2_latestFromBrandReleaseAPIURL(t *testing.T) {
	f := newFixture(t)
	f.host.setLatest(t, newTag)
	var rel update.Release
	var err error
	f.run(t, func() { rel, err = f.u.Latest(context.Background()) })
	if err != nil || rel.Tag != newTag {
		t.Fatalf("Latest = %+v, %v; want tag %s", rel, err, newTag)
	}
	if got := f.host.requests(); !slices.Equal(got, []string{brand.ReleaseAPIURL}) {
		t.Errorf("requests = %v, want only brand.ReleaseAPIURL", got)
	}
	f.assertUntouched(t)
}

func TestF05_A2_badTagFormatRefusedBeforeDownload(t *testing.T) {
	bad := []string{"", "latest", "1.3", "v1.3", "1.3.0.1", "v1.3.0+build.5", "V1.3.0", "v01.3.0",
		"v1.3.0/../../x", "../v1.3.0", "v1.3.0 ", "v1.3.0\n", "v1.3.0?x=1", "v1.3.0#x", "v1.3.0%2f"}
	for _, tag := range bad {
		t.Run(tag, func(t *testing.T) {
			f := newFixture(t)
			f.host.setLatest(t, tag)
			var err error
			f.run(t, func() { _, err = f.u.Latest(context.Background()) })
			if err == nil {
				t.Errorf("Latest accepted tag %q", tag)
			}
			f.run(t, func() { _, err = f.u.Apply(context.Background(), update.Release{Tag: tag}) })
			if err == nil {
				t.Errorf("Apply accepted tag %q", tag)
			}
			for _, r := range f.host.requests() {
				if r != brand.ReleaseAPIURL {
					t.Errorf("request made for tag %q: %s", tag, r)
				}
			}
			f.assertUntouched(t)
		})
	}
}

func TestF05_A2_dailyCheckDueAndConfigKeyDisables(t *testing.T) {
	on := config.Default(t.TempDir())
	off := on
	off.UpdateCheck = false
	now := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		cfg  config.Config
		last time.Time
		want bool
	}{
		{"never checked", on, time.Time{}, true},
		{"checked 23h59m ago", on, now.Add(-(24*time.Hour - time.Minute)), false},
		{"checked a day ago", on, now.Add(-24 * time.Hour), true},
		{"checked a week ago", on, now.Add(-7 * 24 * time.Hour), true},
		{"disabled, never checked", off, time.Time{}, false},
		{"disabled, checked a week ago", off, now.Add(-7 * 24 * time.Hour), false},
	}
	for _, c := range cases {
		if got := update.Due(c.cfg, c.last, now); got != c.want {
			t.Errorf("%s: Due = %v, want %v", c.name, got, c.want)
		}
	}
}
