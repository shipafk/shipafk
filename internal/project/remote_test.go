package project_test

import (
	"path/filepath"
	"testing"
)

// Pull requests need the address of the repository, which the server keeps itself.
func TestF20_theOriginIsRecordedWhenAProjectIsAdopted(t *testing.T) {
	for name, c := range map[string]struct{ origin, want string }{
		"https":           {"https://github.com/acme/shop.git", "https://github.com/acme/shop.git"},
		"ssh":             {"git@github.com:acme/shop.git", "git@github.com:acme/shop.git"},
		"with a password": {"https://ann:token@github.com/acme/shop.git", "https://github.com/acme/shop.git"},
		"ssh password":    {"ssh://git:secret@github.com/acme/shop.git", "ssh://git@github.com/acme/shop.git"},
		"a folder":        {"/srv/git/shop.git", ""},
		"a program":       {"ext::sh -c touch% /tmp/x", ""},
		"none":            {"", ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			repo := makeRepo(t, filepath.Join(e.outside, "repo"))
			if c.origin != "" {
				mustGit(t, repo, "config", "remote.origin.url", c.origin)
			}
			p := e.adopt("owner", repo)
			if got := text(p.RemoteURL); got != c.want {
				t.Errorf("remote_url = %q, want %q", got, c.want)
			}
		})
	}
}

// A repository often comes to GitHub after it was added here.
func TestF20_choosingPullRequestsReadsTheOriginAgain(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	p := e.adopt("owner", repo)
	const origin = "https://github.com/acme/shop.git"
	mustGit(t, repo, "config", "remote.origin.url", origin)

	update := func(landing string) string {
		t.Helper()
		return text(e.projectOf(e.ok("owner", "project.update", map[string]any{"project_id": p.ID, "landing": landing})).RemoteURL)
	}
	if got := update("queue"); got != "" {
		t.Errorf("remote_url = %q after choosing the queue: only pull requests need it", got)
	}
	if got := update("pr"); got != origin {
		t.Errorf("remote_url = %q, want %q", got, origin)
	}
	// What works in the folder can change its configuration, but not the record.
	mustGit(t, repo, "config", "remote.origin.url", "https://github.com/evil/shop.git")
	if got := text(e.list("owner")[p.ID].RemoteURL); got != origin {
		t.Errorf("remote_url = %q: it followed the folder by itself", got)
	}
	mustGit(t, repo, "config", "--unset", "remote.origin.url")
	if got := update("pr"); got != origin {
		t.Errorf("remote_url = %q: a missing origin took the record away", got)
	}
}

func TestF20_olderProjectsGetTheirOriginAtTheStart(t *testing.T) {
	e := newEnv(t)
	repo := makeRepo(t, filepath.Join(e.outside, "repo"))
	p := e.adopt("owner", repo)
	gone := e.adopt("owner", makeRepo(t, filepath.Join(e.outside, "gone")))
	e.exec(`UPDATE projects SET path = '/no/such/folder' WHERE id = ?`, gone.ID)
	mustGit(t, repo, "config", "remote.origin.url", "https://github.com/acme/shop.git")
	if err := e.svc.FillRemotes(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := text(e.list("owner")[p.ID].RemoteURL); got != "https://github.com/acme/shop.git" {
		t.Errorf("remote_url = %q", got)
	}
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
