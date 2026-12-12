package cli_test

import (
	"bytes"
	"flag"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shipafk/shipafk/internal/brand"
	"github.com/shipafk/shipafk/internal/cli"
	"github.com/shipafk/shipafk/internal/version"
)

const root = "../.."

func TestF05_B_cliFlagSubcommandsNoCobra(t *testing.T) {
	const prog = "prog-under-test"
	newApp := func() *cli.App {
		a := cli.NewApp(prog)
		a.Register(cli.Command{Name: "echo", Summary: "print the words given", Run: func(args []string, stdout, stderr io.Writer) int {
			fs := flag.NewFlagSet("echo", flag.ContinueOnError)
			fs.SetOutput(stderr)
			upper := fs.Bool("upper", false, "upper-case")
			if err := fs.Parse(args); err != nil {
				return 2
			}
			s := strings.Join(fs.Args(), " ")
			if *upper {
				s = strings.ToUpper(s)
			}
			fmt.Fprint(stdout, s)
			return 0
		}})
		a.Register(cli.Command{Name: "fail", Summary: "exit with 3", Run: func([]string, io.Writer, io.Writer) int { return 3 }})
		return a
	}
	call := func(a *cli.App, args ...string) (int, string, string) {
		var out, errOut bytes.Buffer
		code := a.Run(args, &out, &errOut)
		return code, out.String(), errOut.String()
	}

	t.Run("dispatches with the arguments after the command name", func(t *testing.T) {
		code, out, _ := call(newApp(), "echo", "--upper", "a", "b")
		if code != 0 || out != "A B" {
			t.Errorf("echo --upper a b = %d, %q; want 0, %q", code, out, "A B")
		}
	})
	t.Run("exit code of the command is the exit code of Run", func(t *testing.T) {
		if code, _, _ := call(newApp(), "fail"); code != 3 {
			t.Errorf("exit code = %d, want 3", code)
		}
	})
	t.Run("a command's own flag error stays the command's", func(t *testing.T) {
		code, _, errOut := call(newApp(), "echo", "--no-such-flag")
		if code != 2 || !strings.Contains(errOut, "no-such-flag") {
			t.Errorf("= %d, stderr %q; want 2 naming the flag", code, errOut)
		}
	})
	t.Run("unknown command fails and names the known ones", func(t *testing.T) {
		code, out, errOut := call(newApp(), "nope")
		if code == 0 || !strings.Contains(errOut, "nope") || !strings.Contains(out+errOut, "echo") {
			t.Errorf("= %d, stdout %q, stderr %q; want non-zero, the unknown name and the command list", code, out, errOut)
		}
	})
	for _, h := range []string{"--help", "-h", "help"} {
		t.Run("usage on "+h, func(t *testing.T) {
			code, out, _ := call(newApp(), h)
			if code != 0 {
				t.Errorf("exit code = %d, want 0", code)
			}
			for _, want := range []string{prog, "echo", "print the words given", "fail", "exit with 3"} {
				if !strings.Contains(out, want) {
					t.Errorf("usage lacks %q: %q", want, out)
				}
			}
		})
	}
	t.Run("duplicate or empty command name panics", func(t *testing.T) {
		for name, c := range map[string]cli.Command{
			"duplicate": {Name: "echo", Run: func([]string, io.Writer, io.Writer) int { return 0 }},
			"empty":     {Name: "", Run: func([]string, io.Writer, io.Writer) int { return 0 }},
		} {
			func() {
				defer func() {
					if recover() == nil {
						t.Errorf("Register accepted a %s command", name)
					}
				}()
				newApp().Register(c)
			}()
		}
	})
	t.Run("default app is named by the brand constant and has --version", func(t *testing.T) {
		var out, errOut bytes.Buffer
		if code := cli.Main([]string{"--help"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), brand.CLIBinary) {
			t.Errorf("Main(--help) = %d, stdout %q; want 0 naming %q", code, out.String(), brand.CLIBinary)
		}
		out.Reset()
		if code := cli.Main([]string{"--version"}, &out, &errOut); code != 0 || version.Version == "" || !strings.Contains(out.String(), version.Version) {
			t.Errorf("Main(--version) = %d, stdout %q; want 0 and %q", code, out.String(), version.Version)
		}
	})
	t.Run("no cobra, viper or other parser library", func(t *testing.T) {
		for _, bad := range []string{"spf13/cobra", "spf13/viper", "urfave/cli", "alecthomas/kingpin"} {
			if gomod, err := os.ReadFile(filepath.Join(root, "go.mod")); err != nil || strings.Contains(string(gomod), bad) {
				t.Errorf("go.mod (err %v) requires %s", err, bad)
			}
		}
		var files []string
		for _, d := range []string{"internal/cli", "cmd/cli"} {
			all, _ := filepath.Glob(filepath.Join(root, d, "*.go"))
			files = append(files, all...)
		}
		files = slices.DeleteFunc(files, func(f string) bool { return strings.HasSuffix(f, "_test.go") })
		if len(files) < 2 {
			t.Fatalf("expected sources in internal/cli and cmd/cli, found %v", files)
		}
		for _, f := range files {
			af, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, im := range af.Imports {
				p, _ := strconv.Unquote(im.Path.Value)
				if strings.Contains(p, "spf13/") || strings.Contains(p, "urfave/") || strings.Contains(p, "kingpin") {
					t.Errorf("%s imports %s", f, p)
				}
			}
		}
	})
}
