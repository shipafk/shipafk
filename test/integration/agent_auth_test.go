//go:build integration

package integration_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/integrations"
	"github.com/shipafk/shipafk/internal/agentauth"
	"github.com/shipafk/shipafk/internal/daemon"
	"github.com/shipafk/shipafk/internal/feature"
	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/platform"
	"github.com/shipafk/shipafk/internal/transport/client"
	"github.com/shipafk/shipafk/test/harness"
)

// F-12 end to end: the real daemon with the agent switch on, the bundled agent manifest and
// the real adapter, against a stub of the agent's program on PATH. The integration screen
// and agent.auth.status must say the same about each member. The program's name, the agent
// id and the variable of the configuration folder are read at run time.

// agentTB gives the harness a data folder whose config.json is written before the start.
type agentTB struct {
	testing.TB
	dir string
}

func (a agentTB) TempDir() string { return a.dir }

func agentManifest(t *testing.T) integration.Manifest {
	t.Helper()
	for _, m := range integration.Load(integrations.FS, "", nil) {
		if m.Category == "agent" && len(m.Detect.Command) > 0 {
			return m
		}
	}
	t.Fatal("no bundled manifest of an agent")
	return integration.Manifest{}
}

func agentModule(t *testing.T, order int) daemon.Module {
	t.Helper()
	for _, m := range daemon.Registered() {
		if m.Order == order {
			return m
		}
	}
	t.Fatalf("no daemon module registered at order %d", order)
	return daemon.Module{}
}

// agentStub writes the program: a version, and a status that answers with the account file
// of the folder variable, or without the variable with the owner's file.
func agentStub(t *testing.T, dir, name, variable string) {
	t.Helper()
	owner := filepath.Join(dir, "owner-account")
	file, body := name, "#!/bin/sh\n"+
		"if [ \"$1\" = \"--version\" ]; then echo 99.0.0; exit 0; fi\n"+
		"if [ -n \"$"+variable+"\" ]; then f=\"$"+variable+"/account\"; else f='"+owner+"'; fi\n"+
		"[ -f \"$f\" ] || exit 1\n"+
		"cat \"$f\"\n"
	if runtime.GOOS == "windows" {
		file, body = name+".cmd", "@echo off\r\n"+
			"if \"%1\"==\"--version\" (echo 99.0.0& exit /b 0)\r\n"+
			"set \"f="+owner+"\"\r\n"+
			"if defined "+variable+" set \"f=%"+variable+"%\\account\"\r\n"+
			"if not exist \"%f%\" exit /b 1\r\n"+
			"type \"%f%\"\r\n"
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeAccount(t *testing.T, path, email string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(`{"email":"`+email+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
}

type agentView struct {
	installed, identity string
	signedIn            bool
}

func fromStatus(t *testing.T, c *client.Client, agentID string) agentView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, "agent.auth.status", map[string]any{"agent": agentID}, nil)
	if err != nil {
		t.Fatalf("agent.auth.status: %v", err)
	}
	var s struct {
		Installed *string `json:"installed"`
		SignedIn  bool    `json:"signed_in"`
		Identity  *string `json:"identity"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	v := agentView{signedIn: s.SignedIn}
	if s.Installed != nil {
		v.installed = *s.Installed
	}
	if s.Identity != nil {
		v.identity = *s.Identity
	}
	return v
}

func fromList(t *testing.T, c *client.Client, id string) agentView {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	raw, err := c.Call(ctx, "integration.list", map[string]any{}, nil)
	if err != nil {
		t.Fatalf("integration.list: %v", err)
	}
	var res struct {
		Integrations []struct {
			ID        string  `json:"id"`
			Status    string  `json:"status"`
			Identity  *string `json:"identity"`
			Installed *string `json:"installed"`
			Scope     string  `json:"scope"`
		} `json:"integrations"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Integrations {
		if r.ID != id || r.Scope != "member" {
			continue
		}
		v := agentView{signedIn: r.Status == "connected"}
		if r.Installed != nil {
			v.installed = *r.Installed
		}
		if r.Identity != nil {
			v.identity = *r.Identity
		}
		return v
	}
	t.Fatalf("integration.list has no member row of %s", id)
	return agentView{}
}

func TestF12_2_integrationListAndAgentStatusAgreeForTwoMembers(t *testing.T) {
	m := agentManifest(t)
	stubs := harness.NewStubs(t)
	stubs.Install()

	home := t.TempDir()
	l := platform.Paths(runtime.GOOS, func(string) string { return "" }, home)
	cfg, err := json.Marshal(map[string]any{"features": []string{string(feature.Agent)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.Config, cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	r := harness.Start(agentTB{t, home}, harness.Options{Modules: []daemon.Module{
		agentModule(t, daemon.OrderTerminal), agentModule(t, daemon.OrderIntegration), agentModule(t, daemon.OrderAgent),
	}})
	owner := r.PairOwner(t)
	member := r.PairMember(t, "member")

	auth, ok := daemon.Lookup[*agentauth.Service](r.Deps)
	if !ok {
		t.Fatal("the agent module provides no sign-in service")
	}
	if env, err := auth.ConfigEnv(context.Background(), owner.MemberID); err != nil || len(env) != 0 {
		t.Fatalf("the owner gets %d extra variables (%v), want none", len(env), err)
	}
	env, err := auth.ConfigEnv(context.Background(), member.MemberID)
	if err != nil || len(env) != 1 {
		t.Fatalf("the member gets %d extra variables (%v), want one", len(env), err)
	}
	variable, dir, _ := strings.Cut(env[0], "=")
	t.Setenv(variable, "") // the owner uses the default folder, whatever this machine has set
	agentStub(t, stubs.Dir, m.Detect.Command[0], variable)

	agree := func(who string, c *client.Client, want agentView) {
		t.Helper()
		status, list := fromStatus(t, c, m.Adapter), fromList(t, c, m.ID)
		if status != want || list != want {
			t.Errorf("%s: agent.auth.status %+v, integration.list %+v, want %+v", who, status, list, want)
		}
	}
	writeAccount(t, filepath.Join(stubs.Dir, "owner-account"), "owner@example.com")
	writeAccount(t, filepath.Join(dir, "account"), "member@example.com")
	agree("owner", owner.Client, agentView{installed: "99.0.0", identity: "owner@example.com", signedIn: true})
	agree("member", member.Client, agentView{installed: "99.0.0", identity: "member@example.com", signedIn: true})

	viewer := r.PairMember(t, "viewer")
	ctx, cancel := context.WithTimeout(context.Background(), harness.Wait)
	defer cancel()
	if _, err := viewer.Client.Call(ctx, "agent.auth.status", map[string]any{"agent": m.Adapter}, nil); err == nil {
		t.Error("a viewer may read the sign-in state")
	}
}
