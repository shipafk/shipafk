//go:build integration

package security_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/pairing"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/rpc"
	"github.com/shipafk/shipafk/internal/testkit"
	"github.com/shipafk/shipafk/test/harness"
)

// The labels of the marked secrets, one for each place a secret can enter. The harness adds
// its own for the pairing tokens and keys it makes.
const (
	envValue    = "env value"
	envReplaced = "env value that was replaced"
	envInFile   = "env value written into the file by hand"
	toolToken   = "integration token"
	dbPassword  = "database password"
	dbChanged   = "database password after a change"
	hookToken   = "hook token"
	inviteToken = "pairing token of an invite"
	inviteHalf  = "secret part of a pairing token of an invite"
	promptText  = "prompt"
	fileText    = "content of a file"
	deletedText = "content of a deleted file"
	attachText  = "content of an attachment"
)

// within reports whether name is below dir.
func within(dir, name string) bool {
	rel, err := filepath.Rel(dir, name)
	return err == nil && filepath.IsLocal(rel)
}

// mayHold is the table of the files that are meant to hold a secret. A label that is not
// named here is allowed in no file at all.
func (w *world) mayHold(label, name string) bool {
	data := w.r.Layout.Data
	base := filepath.Base(name)
	switch label {
	case envValue, envInFile:
		// The env file of the checkout, and the copy a worktree gets.
		return name == filepath.Join(w.repo, ".env") ||
			within(filepath.Join(data, "worktrees"), name) && strings.HasPrefix(base, ".env")
	case fileText:
		return name == filepath.Join(w.repo, "kept.txt") || name == filepath.Join(w.repo, "data.sql")
	case deletedText:
		lower := strings.ToLower(name)
		return strings.Contains(lower, "trash") || strings.Contains(lower, "$recycle")
	case attachText:
		return within(filepath.Join(data, "sessions"), name) && filepath.Base(filepath.Dir(name)) == "attachments"
	case promptText:
		// The history of a session: its rows in the database and its files.
		db := w.r.Layout.DB
		return within(filepath.Join(data, "sessions"), name) ||
			filepath.Dir(name) == filepath.Dir(db) && strings.HasPrefix(base, filepath.Base(db))
	case hookToken:
		return name == w.tokenFile // written by the stub of the agent, for this test
	}
	return false
}

// scanFiles searches every file below roots and returns the labels found where they may be.
func scanFiles(t *testing.T, secrets *testkit.Secrets, mayHold func(label, name string) bool, roots ...string) map[string]bool {
	t.Helper()
	found := map[string]bool{}
	for _, root := range roots {
		err := filepath.WalkDir(root, func(name string, e fs.DirEntry, err error) error {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(root, name)
			if err != nil {
				return err
			}
			if labels := secrets.Leaks([]byte(rel)); len(labels) > 0 {
				t.Errorf("a file name below a scanned folder holds: %s", strings.Join(labels, ", "))
				return nil
			}
			var content []byte
			switch {
			case e.Type().IsRegular():
				content, err = os.ReadFile(name)
			case e.Type()&fs.ModeSymlink != 0:
				var to string
				to, err = os.Readlink(name)
				content = []byte(to)
			default:
				return nil // a folder, a socket or a pipe
			}
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			for _, label := range secrets.Leaks(content) {
				if mayHold != nil && mayHold(label, name) {
					found[label] = true
					continue
				}
				t.Errorf("%s is in the file %s", label, rel)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return found
}

// scanDatabase searches every value of every table. Only the history of sessions is meant to
// hold one of the secrets in clear: the prompt.
func (w *world) scanDatabase(t *testing.T) {
	t.Helper()
	var tables []string
	rows, err := w.r.DB.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(tables, "audit_log") || !slices.Contains(tables, "session_events") {
		t.Fatal("the list of tables has no audit log or no session events")
	}
	for _, table := range tables {
		rows, err := w.r.DB.Query(`SELECT * FROM "` + table + `"`)
		if err != nil {
			t.Fatal(err)
		}
		columns, err := rows.Columns()
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			values, into := make([]any, len(columns)), make([]any, len(columns))
			for i := range values {
				into[i] = &values[i]
			}
			if err := rows.Scan(into...); err != nil {
				t.Fatal(err)
			}
			for i, v := range values {
				var b []byte
				switch x := v.(type) {
				case string:
					b = []byte(x)
				case []byte:
					b = x
				}
				for _, label := range w.r.Secrets.Leaks(b) {
					if label == promptText && strings.HasPrefix(table, "session_events") {
						continue
					}
					t.Errorf("%s is in the database, table %s, column %s", label, table, columns[i])
				}
			}
		}
		if err := errors.Join(rows.Err(), rows.Close()); err != nil {
			t.Fatal(err)
		}
	}
}

// absent fails when data holds a secret other than the ones allowed there.
func (w *world) absent(t *testing.T, where string, data []byte, allowed ...string) {
	t.Helper()
	for _, label := range w.r.Secrets.Leaks(data) {
		if !slices.Contains(allowed, label) {
			t.Errorf("%s holds: %s", where, label)
		}
	}
}

// openPush opens a sealed notification as the device that receives it does.
func openPush(t *testing.T, serverID string, d *harness.Device, sealed []byte) []byte {
	t.Helper()
	private, err := ecdh.X25519().NewPrivateKey(d.Key.Private)
	if err != nil {
		t.Fatal("the device key cannot be used")
	}
	k, err := hpke.NewDHKEMPrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	if len(sealed) <= 32 {
		t.Fatal("the sealed notification is too short")
	}
	r, err := hpke.NewRecipient(sealed[:32], k, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), []byte("push/1"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := r.Open(append([]byte(serverID), d.Key.Public...), sealed[32:])
	if err != nil {
		t.Fatal(err)
	}
	return plain
}

// readTerminal attaches to a terminal, types input if there is any, and reads until want is
// in the output. The output is what the process prints for its member, so it is not judged;
// the caller uses it to know that a secret did go through the terminal.
func (w *world) readTerminal(t *testing.T, terminalID, input, want string) {
	t.Helper()
	w.ok(t, "terminal.attach", map[string]any{"terminal_id": terminalID, "cols": 200, "rows": 50, "replay": true}, false, nil)
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	ch, err := w.owner.Client.OpenChannel(ctx, "terminal", terminalID)
	if err != nil {
		t.Fatalf("open the terminal: %v", err)
	}
	defer func() { _ = ch.Close() }()
	if input != "" {
		if err := ch.Write(ctx, []byte(input)); err != nil {
			t.Fatalf("type into the terminal: %v", err)
		}
	}
	var out []byte
	for !bytes.Contains(out, []byte(want)) {
		b, err := ch.Read(ctx)
		if err != nil {
			t.Fatalf("the terminal ended or fell silent after %d bytes without the expected output", len(out))
		}
		out = append(out, b...)
	}
}

// runProcesses runs an action and a service that print the env values, and a shell in which
// they are printed by hand.
func (w *world) runProcesses(t *testing.T, value string) {
	t.Helper()
	var run struct {
		RunID string `json:"run_id"`
	}
	w.ok(t, "action.run", map[string]any{"project_id": projectID, "action_id": "print", "root": "main"}, false, &run)
	for deadline := time.Now().Add(waitFor); ; time.Sleep(50 * time.Millisecond) {
		var state string
		if err := w.r.DB.QueryRow(`SELECT state FROM action_runs WHERE id = ?`, run.RunID).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the action did not end")
		}
	}
	log, err := os.ReadFile(filepath.Join(w.r.Layout.Data, "logs", "actions", run.RunID+".log"))
	if err != nil || !bytes.Contains(log, []byte("action-ran")) {
		t.Error("the action's log does not hold its output, so the search proves nothing about it")
	}
	w.absent(t, "the action log", log)
	w.ok(t, "action.runs", map[string]any{"project_id": projectID, "action_id": nil}, false, nil)

	service := map[string]any{"project_id": projectID, "action_id": "printdev", "root": "main"}
	var started struct {
		Service struct {
			TerminalID *string `json:"terminal_id"`
		} `json:"service"`
	}
	w.ok(t, "service.start", service, false, &started)
	if started.Service.TerminalID == nil {
		t.Fatal("the service has no terminal")
	}
	w.readTerminal(t, *started.Service.TerminalID, "", value)
	listed := w.ok(t, "service.list", map[string]any{"project_id": projectID}, false, nil)
	w.absent(t, "the answer of service.list", listed)
	w.ok(t, "service.stop", service, false, nil)

	var shell struct {
		TerminalID string `json:"terminal_id"`
	}
	w.ok(t, "terminal.open", map[string]any{"project_id": projectID, "root": "main", "shell": nil, "cols": 200, "rows": 50},
		false, &shell)
	input := "cat .env\n"
	if runtime.GOOS == "windows" {
		input = "type .env\r"
	}
	w.readTerminal(t, shell.TerminalID, input, value)
	w.absent(t, "the answer of terminal.list", w.ok(t, "terminal.list", map[string]any{"project_id": nil}, false, nil))
	w.ok(t, "terminal.close", map[string]any{"terminal_id": shell.TerminalID}, false, nil)
}

// failCheck lands a session whose check prints the env values of its worktree and fails.
func (w *world) failCheck(t *testing.T) {
	t.Helper()
	sessionID, dir := w.treeSession(t)
	env, err := os.ReadFile(filepath.Join(w.repo, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ".env"), string(env)) // the copy a worktree gets
	writeFile(t, filepath.Join(dir, "work.txt"), "work\n")
	git(t, dir, "add", "work.txt")
	git(t, dir, "commit", "-m", "work")
	// A main checkout with untracked files stops a landing with main_checkout_dirty. That is
	// right, but not what this test is about, so git ignores the two files of the scenario.
	exclude := filepath.Join(w.repo, ".git", "info", "exclude")
	if err := os.MkdirAll(filepath.Dir(exclude), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(exclude, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString("/kept.txt\n/data.sql\n")
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	var landed struct {
		Landing struct {
			ID string `json:"id"`
		} `json:"landing"`
	}
	w.ok(t, "landing.enqueue", map[string]any{"session_id": sessionID}, false, &landed)
	w.landingState(t, landed.Landing.ID, "checks_failed", 0)
	log, err := os.ReadFile(filepath.Join(w.r.Layout.Data, "logs", "landing", landed.Landing.ID+".log"))
	if err != nil || !bytes.Contains(log, []byte("check-ran")) {
		t.Error("the check's log does not hold its output, so the search proves nothing about it")
	}
	w.absent(t, "the check log", log)
	w.absent(t, "the answer of landing.list", w.ok(t, "landing.list", map[string]any{"project_id": projectID}, false, nil))
}

// TestLeaks_oneLongScenarioLeavesNoSecretWhereItDoesNotBelong puts a marked secret in every
// place one can enter, then searches everything the daemon wrote and sent.
func TestLeaks_oneLongScenarioLeavesNoSecretWhereItDoesNotBelong(t *testing.T) {
	check := "echo check-ran; cat .env; exit 1"
	if runtime.GOOS == "windows" {
		check = "echo check-ran& type .env& exit 1"
	}
	w := newWorld(t, worldOptions{check: check})
	s := w.r.Secrets
	values := map[string]string{}
	for _, label := range []string{envValue, envReplaced, envInFile, toolToken, dbPassword, dbChanged,
		promptText, fileText, deletedText, attachText} {
		values[label] = s.New(t, label)
	}

	// tried makes a call that may be refused: neither the answer nor the error may hold a secret.
	tried := func(method string, params map[string]any, proven bool) {
		t.Helper()
		raw, refused := w.call(t, method, params, proven)
		w.absent(t, "the answer of "+method, raw)
		if refused != nil {
			w.absent(t, "the error of "+method, []byte(refused.Message))
		}
	}
	// done is tried for a call that must succeed, so that the secret has gone in.
	done := func(method string, params map[string]any, proven bool) json.RawMessage {
		t.Helper()
		raw := w.ok(t, method, params, proven, nil)
		w.absent(t, "the answer of "+method, raw)
		return raw
	}

	// Env values: one written by hand, one replaced, one set through the daemon.
	writeFile(t, filepath.Join(w.repo, ".env"), "BY_HAND="+values[envInFile]+"\nAPI_KEY="+values[envReplaced]+"\n")
	envFile := map[string]any{"project_id": projectID, "path": ".env"}
	done("env.set", map[string]any{"project_id": projectID, "path": ".env", "key": "API_KEY", "value": values[envValue],
		"apply_to_worktrees": false}, true)
	done("env.files", map[string]any{"project_id": projectID}, false)
	done("env.get", envFile, false)
	done("env.history", envFile, false)
	shown := w.ok(t, "env.reveal", map[string]any{"project_id": projectID, "path": ".env", "key": "API_KEY"}, true, nil)
	w.absent(t, "the answer of env.reveal", shown, envValue)
	tried("env.set", map[string]any{"project_id": projectID, "path": "nowhere/.env", "key": "API_KEY",
		"value": values[envValue], "apply_to_worktrees": false}, true)

	// The token of an integration.
	done("integration.connect.submit", map[string]any{"id": toolID, "method": "token",
		"values": map[string]string{toolField: values[toolToken]}, "scope": "member"}, true)
	done("integration.check", map[string]any{"id": toolID, "scope": "member"}, false)
	done("integration.list", map[string]any{}, false)

	// A database password, set, changed and used against a port where nothing listens.
	connection := map[string]any{"project_id": projectID, "name": "remote", "engine": "postgres", "kind": "remote",
		"host": "127.0.0.1", "port": 1, "database": "d", "username": "u", "password": values[dbPassword], "ssl_mode": "disable"}
	var created struct {
		Connection struct {
			ID string `json:"id"`
		} `json:"connection"`
	}
	raw := done("db.connections.create", connection, false)
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	connectionID := created.Connection.ID
	done("db.connections.update", map[string]any{"connection_id": connectionID, "password": values[dbChanged]}, false)
	tried("db.connections.test", map[string]any{"connection_id": connectionID}, false)
	tried("db.query", map[string]any{"connection_id": connectionID, "sql": "SELECT 1"}, false)
	tried("db.schema", map[string]any{"connection_id": connectionID}, false)
	connection["engine"] = "no-such-engine" // refused by the schema, with the password in it
	tried("db.connections.create", connection, false)

	// A session, so that the hook token exists (liveSession marks it), and pairing tokens.
	sessionID, token := w.liveSession(t)
	for method, params := range map[string]map[string]any{
		"device.invite": {},
		"member.invite": {"role": "viewer", "project_ids": []string{projectID}},
	} {
		var out struct {
			URI string `json:"invite_uri"`
		}
		w.ok(t, method, params, false, &out)
		info, err := pairing.Parse(out.URI)
		if err != nil {
			t.Fatalf("%s: the pairing string does not parse", method)
		}
		s.Add(t, inviteToken, info.Token)
		_, half, _ := strings.Cut(info.Token, ".")
		s.Add(t, inviteHalf, half)
	}

	// Files: one kept, one deleted, one attached to the session.
	writeAs := func(name, content string) {
		done("fs.write", map[string]any{"project_id": projectID, "root": "main", "path": name,
			"content": content + "\n", "if_match": nil}, false)
	}
	writeAs("kept.txt", values[fileText])
	writeAs("gone.txt", values[deletedText])
	writeAs("data.sql", values[fileText])
	// No container runs, so an import and an export stop before they start a program.
	local := w.localDB(t)
	tried("db.import", map[string]any{"connection_id": local, "path": "data.sql"}, false)
	tried("db.export", map[string]any{"connection_id": local, "path": "out.sql"}, false)
	done("fs.delete", map[string]any{"project_id": projectID, "root": "main", "path": "gone.txt"}, false)
	done("fs.list", map[string]any{"project_id": projectID, "root": "main", "path": ""}, false)
	done("git.status", map[string]any{"project_id": projectID, "root": "main"}, false)
	var attached struct {
		AttachmentID string `json:"attachment_id"`
		Upload       string `json:"upload"`
	}
	w.ok(t, "session.attach.begin", map[string]any{"session_id": sessionID, "name": "note.txt",
		"size": len(values[attachText])}, false, &attached)
	w.upload(t, attached.Upload, values[attachText])

	// The prompt holds values the daemon knows from an env file and from the vault. They are
	// masked before it is stored or sent; the rest of it is kept.
	prompt := strings.Join([]string{values[promptText], values[envValue], values[toolToken]}, " ")

	// Refused calls that carry the prompt: by the schema, and by the handlers.
	refusedWith := func(method string, params map[string]any) {
		t.Helper()
		raw, refused := w.call(t, method, params, false)
		if refused == nil {
			t.Errorf("%s was expected to be refused", method)
			w.absent(t, "the answer of "+method, raw)
			return
		}
		w.absent(t, "the error of "+method, []byte(refused.Message))
	}
	for _, attachment := range []string{"no-such-attachment", "att_01J0000000000000000000000A"} {
		refusedWith("session.prompt", map[string]any{"session_id": sessionID, "text": prompt, "attachments": []string{attachment}})
	}
	start := startParams()
	start["base_branch"], start["prompt"] = "no-such-branch", prompt
	refusedWith("session.start", start)

	// The prompt, then what the agent reports of its turn.
	done("session.prompt", map[string]any{"session_id": sessionID, "text": prompt,
		"attachments": []string{attached.AttachmentID}}, false)
	hook := func(event map[string]any) {
		t.Helper()
		reply, err := sendHook(w.r.Layout.Hook, token, sessionID, event)
		if err != nil {
			t.Fatalf("hook %s: no reply", event["hook_event_name"])
		}
		w.absent(t, "the reply to a hook", []byte(reply))
	}
	hook(map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": prompt})
	input := map[string]any{"command": "echo " + values[envValue]}
	hook(map[string]any{"hook_event_name": "PreToolUse", "tool_use_id": "tool1", "tool_name": "Bash", "tool_input": input})
	hook(map[string]any{"hook_event_name": "PostToolUse", "tool_use_id": "tool1", "tool_name": "Bash", "tool_input": input,
		"duration_ms": 1, "tool_response": map[string]any{
			// The hook token is in the environment of the agent, so a tool can print it.
			"stdout": strings.Join([]string{values[envValue], values[envInFile], values[toolToken], values[dbChanged], token}, "\n"),
			"stderr": "",
		}})
	// The token with a session it does not belong to: the refusal is logged.
	_, _ = sendHook(w.r.Layout.Hook, token, newUUID(t), map[string]any{"hook_event_name": "Stop"})

	// An approval whose command holds an env value, pushed to the owner's device.
	const registration = "pr_01J0000000000000000000004A"
	done("device.push.register", map[string]any{"push_reg_id": registration}, false)
	w.gw.Register(registration, w.r.Server.SignPublic())
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		// The decision below, or the end of the session, ends the wait.
		_, _ = sendHook(w.r.Layout.Hook, token, sessionID, map[string]any{"hook_event_name": "PermissionRequest",
			"tool_name": "Bash", "tool_input": map[string]any{"command": "deploy " + values[envValue]}})
	}()
	t.Cleanup(func() { w.end(sessionID); <-answered })
	var approvalID string
	for deadline := time.Now().Add(waitFor); ; time.Sleep(20 * time.Millisecond) {
		err := w.r.DB.QueryRow(`SELECT id FROM approvals WHERE session_id = ? AND state = 'pending'`, sessionID).Scan(&approvalID)
		if err == nil && len(w.gw.Requests()) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no approval (%t) or no push (%d requests)", err == nil, len(w.gw.Requests()))
		}
	}
	done("approval.decide", map[string]any{"approval_id": approvalID, "decision": "deny", "message": "not now", "stop": false}, false)
	hook(map[string]any{"hook_event_name": "Stop", "last_assistant_message": "turn finished"})

	// Output of an action, a service, a shell and a failing check.
	before := len(w.gw.Requests())
	w.runProcesses(t, values[envInFile])
	w.failCheck(t)
	// The pushes of the failures go out on their own time; whatever arrives is searched.
	for deadline := time.Now().Add(5 * time.Second); len(w.gw.Requests()) < before+2 && time.Now().Before(deadline); {
		time.Sleep(50 * time.Millisecond)
	}

	// The history of the session holds the prompt and no other secret.
	var events []byte
	for deadline := time.Now().Add(waitFor); ; time.Sleep(50 * time.Millisecond) {
		events = w.ok(t, "session.events", map[string]any{"session_id": sessionID, "after_seq": 0, "limit": 200}, false, nil)
		if bytes.Contains(events, []byte("turn finished")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the last event of the turn was not stored")
		}
	}
	w.absent(t, "the session events", events, promptText)
	if !slices.Contains(s.Leaks(events), promptText) {
		t.Error("the session events do not hold the prompt, so the search proves nothing about them")
	}

	audit := w.ok(t, "audit.list", map[string]any{"before_id": nil, "limit": 100}, false, nil)
	w.absent(t, "the audit log", audit)
	if !bytes.Contains(audit, []byte("entries")) {
		t.Error("the audit log gave no entries")
	}
	w.scanDatabase(t)

	// Notifications to the app: a session's own events carry its prompt.
	for line := range strings.SplitSeq(string(w.heard.bytes()), "\n") {
		method, _, _ := strings.Cut(line, " ")
		var allowed []string
		if strings.HasPrefix(method, "session.") {
			allowed = []string{promptText}
		}
		w.absent(t, "the notification "+method, []byte(line), allowed...)
	}

	// The pushes, as the gateway sees them and as the device reads them.
	requests := w.gw.Requests()
	opened := 0
	for _, req := range requests {
		w.absent(t, "a request at the push gateway", req.Body)
		w.absent(t, "a path at the push gateway", []byte(req.Path))
		var sent struct {
			Sealed []byte `json:"sealed"`
		}
		if json.Unmarshal(req.Body, &sent) == nil && len(sent.Sealed) > 0 {
			w.absent(t, "a notification on the device", openPush(t, w.r.Server.ID(), w.owner, sent.Sealed))
			opened++
		}
	}
	if opened == 0 {
		t.Error("no notification was opened at the gateway")
	}

	// Stopped, so that the database and the logs are complete on disk.
	logFile := w.r.Layout.Log
	w.r.Stop(t)
	if info, err := os.Stat(logFile); err != nil || info.Size() == 0 {
		t.Error("the daemon wrote no log where the test searches")
	}
	w.absent(t, "the captured logs", []byte(w.r.Logs.Text()))
	found := scanFiles(t, s, w.mayHold, w.home, w.base, w.stubs.Dir)
	// The search finds what is there.
	for _, label := range []string{envValue, envInFile, fileText, attachText, hookToken} {
		if !found[label] {
			t.Errorf("%s was not found in the file that holds it, so the search proves nothing", label)
		}
	}
}

// ---- a panic ----

const (
	panicHome     = "SECURITY_TEST_PANIC_HOME"
	panicMethod   = "SECURITY_TEST_PANIC_METHOD"
	panicMessage  = "security test: the handler panics"
	panicSurvived = "security test: the daemon answered after the panic"
)

// panicParams are the methods whose handler is made to panic, each with a secret in its
// params.
func panicParams(secret string) map[string]map[string]any {
	start := startParams()
	start["prompt"] = secret
	return map[string]map[string]any{
		"db.connections.create": {"project_id": projectID, "name": "remote", "engine": "postgres", "kind": "remote",
			"host": "127.0.0.1", "port": 1, "database": "d", "username": "u", "password": secret, "ssl_mode": "disable"},
		"session.start": start,
	}
}

// TestLeaks_aPanicWithASecretInItsParamsLeaksNothing runs a daemon in a process of its own,
// makes a handler panic while its params hold a password or a prompt, and searches the crash
// output and every file.
func TestLeaks_aPanicWithASecretInItsParamsLeaksNothing(t *testing.T) {
	for method := range panicParams("") {
		t.Run(method, func(t *testing.T) { panicIn(t, method) })
	}
}

func panicIn(t *testing.T, method string) {
	t.Helper()
	secrets := testkit.NewSecrets()
	value := secrets.New(t, "secret in the params of the panicking call")
	home, scratch := shortHome(t), t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestLeaks_panicChild$", "-test.v")
	cmd.Env = append(os.Environ(), panicHome+"="+home, panicMethod+"="+method, "GOTRACEBACK=all",
		"TMPDIR="+scratch, "TMP="+scratch, "TEMP="+scratch)
	cmd.Stdin = strings.NewReader(value + "\n") // not the environment, which a crash report may hold
	out, err := cmd.CombinedOutput()

	// The output is searched before anything else and never printed.
	secrets.AssertAbsent(t, "the crash output", out)
	var exit *exec.ExitError
	crashed := errors.As(err, &exit) && bytes.Contains(out, []byte("panic: "+panicMessage))
	survived := err == nil && bytes.Contains(out, []byte(panicSurvived))
	if !crashed && !survived {
		t.Fatalf("the handler did not panic: the process ended with %v and %d bytes of output", err, len(out))
	}
	scanFiles(t, secrets, nil, home, scratch)
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	if info, err := os.Stat(l.Log); err != nil || info.Size() == 0 {
		t.Error("the daemon wrote no log where the test searches")
	}
}

// TestLeaks_panicChild is the other process of the test above. Run without it, it does
// nothing.
func TestLeaks_panicChild(t *testing.T) {
	home := os.Getenv(panicHome)
	if home == "" {
		return
	}
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	method := os.Getenv(panicMethod)
	params, ok := panicParams(strings.TrimSpace(line))[method]
	if !ok {
		t.Fatalf("no params for the method %q", method)
	}
	// The last module puts a handler that panics in the place of a real one.
	panics := daemon.Module{Name: "zz-panic", Order: 1 << 29, Init: func(d *daemon.Deps) error {
		router, ok := daemon.Lookup[*rpc.Router](d)
		if !ok {
			return errors.New("there is no router")
		}
		router.Register(method, func(context.Context, *rpc.Request) (any, error) {
			panic(panicMessage)
		})
		return nil
	}}
	w := newWorld(t, worldOptions{home: home, modules: []daemon.Module{panics}})
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	// A daemon that crashes ends this process here.
	_, err = w.owner.Client.Call(ctx, method, params, nil)
	if err == nil {
		t.Fatal("the call that panics succeeded, so the handler was not replaced")
	}
	t.Log(panicSurvived)
}
