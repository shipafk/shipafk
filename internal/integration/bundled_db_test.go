package integration_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/integration"
	"github.com/shipafk/shipafk/internal/testkit"
)

// F-24, F-26: the bundled database client manifests. The tools are stubs.

func TestF24_A4_databaseManifestsLoadAndValidate(t *testing.T) {
	for _, c := range []struct {
		id, program, min string
		install          map[string][]string
	}{
		{"postgres", "psql", "14", map[string][]string{"darwin": {"brew", "install", "libpq"}}},
		{"mysql", "mysql", "8", nil},
	} {
		if err := integration.Validate(filepath.Join("..", "..", "integrations", c.id, integration.FileName)); err != nil {
			t.Errorf("Validate: %v", err)
		}
		m := s54Bundled(t, c.id)
		if !slices.Equal(m.Detect.Command, []string{c.program, "--version"}) || m.Detect.MinVersion != c.min {
			t.Errorf("%s: detect %+v, want `%s --version` with min_version %s", c.id, m.Detect, c.program, c.min)
		}
		if len(m.Install) != len(c.install) {
			t.Errorf("%s: install %v, want %v", c.id, m.Install, c.install)
		}
		for goos, want := range c.install {
			if !slices.Equal(m.Install[goos], want) {
				t.Errorf("%s: install on %s is %q, want %q", c.id, goos, m.Install[goos], want)
			}
		}
		if len(m.Auth.Scope) != 0 || len(m.Auth.Methods) != 0 || len(m.Auth.Status.Command) != 0 ||
			len(m.Auth.Logout) != 0 || len(m.Env) != 0 || len(m.Actions) != 0 {
			t.Errorf("%s: %+v, want no sign-in, env or actions", c.id, m)
		}
	}
	// The manifest format has no description, so the name carries the PATH note.
	if name := s54Bundled(t, "postgres").Name; !strings.Contains(name, "libpq") || !strings.Contains(name, "PATH") {
		t.Errorf("postgres: name %q does not say that libpq must be put on PATH", name)
	}
}

func TestF24_A5_databaseVersionPatterns(t *testing.T) {
	for _, c := range []struct {
		name, id, output, version string
		exit                      int
		status                    integration.ConnStatus
	}{
		{"PostgreSQL", "postgres", "psql (PostgreSQL) 17.2\n", "17.2", 0, integration.StatusInstalled},
		{"PostgreSQL Homebrew", "postgres", "psql (PostgreSQL) 18.1 (Homebrew)\n", "18.1", 0, integration.StatusInstalled},
		{"PostgreSQL Ubuntu", "postgres", "psql (PostgreSQL) 16.4 (Ubuntu 16.4-0ubuntu0.24.04.2)\n", "16.4", 0, integration.StatusInstalled},
		{"PostgreSQL Windows", "postgres", "psql (PostgreSQL) 14.0\r\n", "14.0", 0, integration.StatusInstalled},
		{"PostgreSQL too old", "postgres", "psql (PostgreSQL) 13.18\n", "", 0, integration.StatusMissing},
		{"PostgreSQL no version", "postgres", "something else 17.2\n", "", 0, integration.StatusMissing},
		{"PostgreSQL failing", "postgres", "psql (PostgreSQL) 17.2\n", "", 1, integration.StatusMissing},

		{"Oracle Linux", "mysql", "mysql  Ver 8.4.3 for Linux on x86_64 (MySQL Community Server - GPL)\n", "8.4.3", 0, integration.StatusInstalled},
		{"Oracle Windows", "mysql", "C:\\Program Files\\MySQL\\MySQL Server 8.4\\bin\\mysql.exe  Ver 8.4.3 for Win64 on x86_64 (MySQL Community Server - GPL)\r\n", "8.4.3", 0, integration.StatusInstalled},
		{"MySQL Homebrew", "mysql", "mysql  Ver 9.1.0 for macos15.0 on arm64 (Homebrew)\n", "9.1.0", 0, integration.StatusInstalled},
		{"MySQL Ubuntu", "mysql", "mysql  Ver 8.0.39-0ubuntu0.24.04.2 for Linux on x86_64 ((Ubuntu))\n", "8.0.39", 0, integration.StatusInstalled},
		{"Percona", "mysql", "mysql  Ver 8.0.36-28 for Linux on x86_64 (Percona Server (GPL), Release 28, Revision 47601f19)\n", "8.0.36", 0, integration.StatusInstalled},
		{"MySQL 5.7", "mysql", "mysql  Ver 14.14 Distrib 5.7.44, for Linux (x86_64) using  EditLine wrapper\n", "", 0, integration.StatusMissing},
		{"MariaDB 10", "mysql", "mysql  Ver 15.1 Distrib 10.11.6-MariaDB, for debian-linux-gnu (x86_64) using  EditLine wrapper\n", "", 0, integration.StatusMissing},
		{"MariaDB 11", "mysql", "mysql from 11.4.2-MariaDB, client 15.2 for osx10.19 (arm64) using  EditLine wrapper\n", "", 0, integration.StatusMissing},
		{"MariaDB with its warning", "mysql", "mysql: Deprecated program name. It will be removed in a future release, use '/usr/bin/mariadb' instead\n" +
			"/usr/bin/mysql from 11.8.3-MariaDB, client 15.2 for debian-linux-gnu (x86_64) using  EditLine wrapper\n", "", 0, integration.StatusMissing},
		{"MySQL failing", "mysql", "mysql  Ver 8.4.3 for Linux on x86_64 (MySQL Community Server - GPL)\n", "", 1, integration.StatusMissing},
	} {
		m := s54Bundled(t, c.id)
		s54Stubs(t, map[string]testkit.StubSpec{m.Detect.Command[0]: {Stdout: c.output, Exit: c.exit}})
		got, err := integration.RunDetect(context.Background(), m.Detect)
		if err != nil || got.Status != c.status || got.Version != c.version {
			t.Errorf("%s: RunDetect = %+v, %v; want %q version %q", c.name, got, err, c.status, c.version)
		}
	}
}
