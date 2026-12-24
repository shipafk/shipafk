//go:build integration

package integration_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/proof"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-22 end to end on the real daemon: the env methods with real device proofs, a stub
// session that prints the values, and then a search for every value in everything the daemon
// wrote or sent. No failure message here prints a value or an answer that may hold one.

// envRig starts a daemon with the env and session modules.
func envRig(t *testing.T) *harness.Rig {
	t.Helper()
	root := ""
	if runtime.GOOS != "windows" {
		root = "/tmp" // short enough for a Unix socket
	}
	home, err := os.MkdirTemp(root, "en")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": []feature.Key{feature.Agent, feature.Sessions, feature.Env}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	mods := []daemon.Module{
		agentModule(t, daemon.OrderVault), agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderAgent),
		agentModule(t, daemon.OrderHook), agentModule(t, daemon.OrderGitOps), agentModule(t, daemon.OrderEnv),
		agentModule(t, daemon.OrderSession),
	}
	// Its order is shared with another module, so it is found by its name.
	for _, m := range daemon.Registered() {
		if m.Name == "env-redact" {
			mods = append(mods, m)
		}
	}
	if len(mods) != 8 {
		t.Fatal("the env-redact module is not registered")
	}
	return harness.Start(agentTB{t, home}, harness.Options{Modules: mods})
}

// envProof signs params for method with the device's proof key and a fresh nonce.
func envProof(t *testing.T, d *harness.Device, method string, params []byte) json.RawMessage {
	t.Helper()
	var challenge struct {
		Nonce string `json:"nonce"`
	}
	sessionOK(t, d.Client, "auth.challenge", map[string]any{}, &challenge)
	nonce, err := base64.StdEncoding.DecodeString(challenge.Nonce)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(proof.SignedBytes(nonce, params, method))
	sig, err := ecdsa.SignASN1(rand.Reader, d.ProofKey, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]string{"nonce": challenge.Nonce, "sig": base64.StdEncoding.EncodeToString(sig)})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// envProven calls method with a proof and returns the result, or the code of the refusal.
func envProven(t *testing.T, d *harness.Device, method string, params map[string]any) (json.RawMessage, string) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	p := envProof(t, d, method, raw)
	ctx, cancel := context.WithTimeout(context.Background(), sessionWait)
	defer cancel()
	res, err := d.Client.Call(ctx, method, json.RawMessage(raw), p)
	var refused *client.CallError
	if errors.As(err, &refused) {
		return nil, refused.DataCode
	}
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return res, ""
}

// envVersion makes a change with a proof and returns the version it made.
func envVersion(t *testing.T, d *harness.Device, method string, params map[string]any) string {
	t.Helper()
	res, code := envProven(t, d, method, params)
	var out struct {
		Version string `json:"version"`
	}
	if code != "" || json.Unmarshal(res, &out) != nil || out.Version == "" {
		t.Fatalf("%s: code %q or no version", method, code)
	}
	return out.Version
}

// envEvents collects every notification a client receives.
type envEvents struct {
	mu  sync.Mutex
	all bytes.Buffer
}

func (e *envEvents) bytes() []byte {
	e.mu.Lock()
	defer e.mu.Unlock()
	return bytes.Clone(e.all.Bytes())
}

func envListen(t *testing.T, c *client.Client) *envEvents {
	t.Helper()
	e := &envEvents{}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case n, ok := <-c.Notifications():
				if !ok {
					return
				}
				e.mu.Lock()
				e.all.WriteString(n.Method + " ")
				e.all.Write(n.Params)
				e.all.WriteByte('\n')
				e.mu.Unlock()
			case <-stop:
				return
			}
		}
	}()
	t.Cleanup(func() { close(stop); <-done })
	return e
}

func TestF22_envValuesAreServedMaskedAndLeakNowhere(t *testing.T) {
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()
	tokenFile := filepath.Join(t.TempDir(), "token")
	approvalStub(t, stubs.Dir, m.Detect.Command[0], tokenFile)

	r := envRig(t)
	owner := r.PairOwner(t)
	member := r.PairMember(t, "member")

	// Every env value of this test. They are also known to the rig, which searches the
	// daemon's and the clients' logs for them when it stops.
	values := testkit.NewSecrets()
	value := func(label string) string {
		t.Helper()
		v := values.New(t, label)
		r.Secrets.Add(t, label, v)
		return v
	}
	first, second, third, production := value("first value"), value("second value"), value("third value"), value("production value")

	// The env files are untracked files of the main checkout, outside the daemon's folders.
	dir := t.TempDir()
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func(name string) []byte {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	sessionGit(t, dir, "init", "-b", "main")
	sessionGit(t, dir, "commit", "--allow-empty", "-m", "first")
	write(brand.ProjectFile, `{"environments":{"production":{"env_file":".env.production","protected":true}}}`)
	write(".env", "# the key\nAPI_KEY="+first+"\nOTHER=1\n")
	write(".env.production", "PAYMENT_KEY="+production+"\n")
	for _, q := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO projects (id, slug, name, path, default_branch, created_at) VALUES (?, 'p', 'P', ?, 'main', 1)`,
			[]any{sessionProject, dir}},
		{`INSERT INTO project_access (project_id, member_id) VALUES (?, ?)`, []any{sessionProject, member.MemberID}},
	} {
		if _, err := r.DB.Exec(q.query, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	ownerEvents, memberEvents := envListen(t, owner.Client), envListen(t, member.Client)

	// Answers that must not carry any value.
	var answers bytes.Buffer
	ask := func(d *harness.Device, method string, params map[string]any, into any) {
		t.Helper()
		var raw json.RawMessage
		sessionOK(t, d.Client, method, params, &raw)
		answers.Write(raw)
		if into != nil {
			if err := json.Unmarshal(raw, into); err != nil {
				t.Fatalf("%s: the result has another shape", method)
			}
		}
	}
	params := func(path string, more ...any) map[string]any {
		p := map[string]any{"project_id": sessionProject, "path": path}
		for i := 0; i < len(more); i += 2 {
			p[more[i].(string)] = more[i+1]
		}
		return p
	}
	reveal := func(d *harness.Device, path, key string) (string, string) {
		t.Helper()
		res, code := envProven(t, d, "env.reveal", params(path, "key", key))
		var out struct {
			Value string `json:"value"`
		}
		if code == "" && json.Unmarshal(res, &out) != nil {
			t.Fatal("env.reveal: the result has another shape")
		}
		return out.Value, code
	}

	// F22.4: a Member sees the keys of a protected file and can do nothing with its values.
	var files struct {
		Files []struct {
			Path      string `json:"path"`
			Protected bool   `json:"protected"`
			Keys      int    `json:"keys"`
		} `json:"files"`
	}
	ask(member, "env.files", map[string]any{"project_id": sessionProject}, &files)
	if len(files.Files) != 2 || files.Files[1].Path != ".env.production" || !files.Files[1].Protected || files.Files[1].Keys != 1 {
		t.Errorf("env.files: %+v", files.Files)
	}
	var entries struct {
		Entries []struct {
			Key string `json:"key"`
		} `json:"entries"`
	}
	ask(member, "env.get", params(".env.production"), &entries)
	if len(entries.Entries) != 1 || entries.Entries[0].Key != "PAYMENT_KEY" {
		t.Error("env.get does not list the key of the protected file")
	}
	refusedParams := params(".env.production", "key", "PAYMENT_KEY")
	sessionRefused(t, member.Client, "env.reveal", refusedParams, "proof_required")
	sessionRefused(t, member.Client, "env.set", params(".env.production", "key", "PAYMENT_KEY", "value", "x", "apply_to_worktrees", false), "proof_required")
	sessionRefused(t, member.Client, "env.unset", params(".env.production", "key", "PAYMENT_KEY", "apply_to_worktrees", false), "proof_required")
	sessionRefused(t, member.Client, "env.restore", params(".env.production", "version_id", "01J00000000000000000000009"), "proof_required")
	if got, code := reveal(member, ".env.production", "PAYMENT_KEY"); got != "" || code != "permission_denied" {
		t.Errorf("a Member's reveal of a protected value: code %q", code)
	}
	if _, code := envProven(t, member, "env.set", params(".env.production", "key", "PAYMENT_KEY", "value", "x", "apply_to_worktrees", false)); code != "permission_denied" {
		t.Errorf("a Member's set of a protected value: code %q", code)
	}
	var reveals int
	if err := r.DB.QueryRow(`SELECT count(*) FROM audit_log WHERE action LIKE 'env.%'`).Scan(&reveals); err != nil || reveals != 0 {
		t.Errorf("%d env audit entries after refusals (%v)", reveals, err)
	}

	// The stub session.
	var started sessionInfo
	sessionOK(t, owner.Client, "session.start", sessionStart(nil, "main"), &started)
	id := started.Session.ID
	var token string
	for deadline := time.Now().Add(sessionWait); token == ""; time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(tokenFile); err == nil {
			token = strings.TrimSpace(string(b))
		}
		if token == "" && time.Now().After(deadline) {
			t.Fatal("the agent did not start")
		}
	}
	hook := func(event map[string]any) {
		t.Helper()
		if _, err := sendHook(r.Layout.Hook, token, id, event); err != nil {
			t.Fatal(err)
		}
	}
	hook(map[string]any{"hook_event_name": "SessionStart", "source": "startup"})
	waitSession(t, owner.Client, id, "awaiting_input")

	storedEvents := func() []byte {
		t.Helper()
		var raw json.RawMessage
		sessionOK(t, owner.Client, "session.events", map[string]any{"session_id": id, "after_seq": 0, "limit": 100}, &raw)
		return raw
	}
	// show has the session print v in a tool's input, its output and the agent's answer.
	// It runs right after a change, so the masker must have loaded the values again.
	show := func(mark, v string) {
		t.Helper()
		input := map[string]any{"command": mark + "-input " + v}
		hook(map[string]any{"hook_event_name": "PreToolUse", "tool_use_id": mark, "tool_name": "Bash", "tool_input": input})
		hook(map[string]any{"hook_event_name": "PostToolUse", "tool_use_id": mark, "tool_name": "Bash", "tool_input": input,
			"tool_response": map[string]any{"stdout": mark + "-output " + v}})
		hook(map[string]any{"hook_event_name": "Stop", "last_assistant_message": mark + "-answer " + v})
		stored := storedEvents()
		for _, part := range []string{"-input", "-output", "-answer"} {
			if !bytes.Contains(stored, []byte(mark+part+" ••••")) {
				t.Errorf("%s%s: no masked text in the events", mark, part)
			}
		}
	}

	show("first", first)
	show("production", production)

	// Set, reveal, change, unset and restore.
	setParams := func(v string) map[string]any {
		return params(".env", "key", "API_KEY", "value", v, "apply_to_worktrees", true)
	}
	envVersion(t, owner, "env.set", setParams(second))
	show("second", second)

	// F22.2: one entry with member, device, file and key, and without the value.
	if got, code := reveal(owner, ".env", "API_KEY"); code != "" || got != second {
		t.Fatalf("env.reveal: code %q or another value", code)
	}
	var who, device, target, detail string
	if err := r.DB.QueryRow(`SELECT member_id, device_id, target, detail FROM audit_log WHERE action = 'env.reveal'`).
		Scan(&who, &device, &target, &detail); err != nil {
		t.Fatal(err)
	}
	if who != owner.MemberID || device != owner.DeviceID || target != ".env#API_KEY" ||
		!strings.Contains(detail, `"file":".env"`) || !strings.Contains(detail, `"key":"API_KEY"`) {
		t.Errorf("the reveal entry: member %q, device %q, target %q", who, device, target)
	}

	withSecond := read(".env")
	changed := envVersion(t, owner, "env.set", setParams(third))
	show("third", third)
	envVersion(t, owner, "env.unset", params(".env", "key", "OTHER", "apply_to_worktrees", true))
	envVersion(t, owner, "env.restore", params(".env", "version_id", changed))
	if !bytes.Equal(read(".env"), withSecond) {
		t.Error("the restored file differs from the earlier one")
	}
	show("restored", second)

	ask(owner, "env.get", params(".env"), nil)
	var history struct {
		Versions []struct {
			ID string `json:"id"`
		} `json:"versions"`
	}
	ask(owner, "env.history", params(".env"), &history)
	if len(history.Versions) != 4 {
		t.Errorf("%d versions, want 4", len(history.Versions))
	}

	// Wait for the last event to reach both devices.
	for _, e := range []*envEvents{ownerEvents, memberEvents} {
		for deadline := time.Now().Add(sessionWait); !bytes.Contains(e.bytes(), []byte("restored-answer")); time.Sleep(20 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("a device did not receive the last event")
			}
		}
	}

	// Answers, events sent, events stored and audit rows.
	values.AssertAbsent(t, "an answer without a reveal", answers.Bytes())
	values.AssertAbsent(t, "an event sent to the owner", ownerEvents.bytes())
	values.AssertAbsent(t, "an event sent to the member", memberEvents.bytes())
	values.AssertAbsent(t, "the stored events", storedEvents())
	rows, err := r.DB.Query(`SELECT coalesce(member_id, ''), coalesce(device_id, ''), action, coalesce(target, ''), detail FROM audit_log`)
	if err != nil {
		t.Fatal(err)
	}
	var audit []string
	for rows.Next() {
		var a, b, c, d, e string
		if err := rows.Scan(&a, &b, &c, &d, &e); err != nil {
			t.Fatal(err)
		}
		audit = append(audit, a, b, c, d, e)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"env.reveal", "env.set", "env.unset", "env.restore"} {
		if !slices.Contains(audit, action) {
			t.Errorf("no %s audit row", action)
		}
	}
	values.AssertAbsent(t, "the audit rows", []byte(strings.Join(audit, "\n")))

	// Everything the daemon wrote: the database with its side files, the logs, the event
	// blobs and whatever else is in its folders. Stop also searches the logs.
	r.Stop(t)
	searched := map[string]bool{}
	roots := []string{r.Layout.Data, filepath.Dir(r.Layout.Config), r.Layout.Logs, filepath.Dir(r.Layout.DB)}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() || searched[path] {
				return nil
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			searched[path] = true
			values.AssertAbsent(t, "the file "+path, b)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{r.Layout.DB, r.Layout.Log} {
		if !searched[filepath.Clean(path)] {
			t.Errorf("%s was not searched", path)
		}
	}
}
