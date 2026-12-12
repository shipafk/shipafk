package cli

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/shipafk/shipafk/internal/brand"
)

func init() {
	Register(Command{Name: "logs", Summary: "print the end of the daemon log, optionally following it", Run: runLogs})
}

// logsPoll is how often --follow looks for new data.
const logsPoll = 200 * time.Millisecond

func runLogs(args []string, stdout, stderr io.Writer) int {
	set := flag.NewFlagSet("logs", flag.ContinueOnError)
	lines, follow := 10, false
	set.IntVar(&lines, "lines", lines, "number of lines to print from the end")
	set.IntVar(&lines, "n", lines, "short for --lines")
	set.BoolVar(&follow, "follow", false, "keep printing what is appended")
	set.BoolVar(&follow, "f", false, "short for --follow")
	if code, done := statusParse(set, args, stdout, stderr); done {
		return code
	}
	if lines < 0 {
		fmt.Fprintf(stderr, "%s logs: --lines must be 0 or more, got %d\n", brand.CLIBinary, lines)
		return 2
	}
	l, err := statusLayout()
	if err != nil {
		fmt.Fprintf(stderr, "%s: %v\n", brand.CLIBinary, err)
		return 1
	}
	f, err := os.Open(l.Log)
	if errors.Is(err, fs.ErrNotExist) {
		fmt.Fprintf(stderr, "%s: no daemon log yet at %s\n", brand.CLIBinary, l.Log)
		return 1
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: cannot read the daemon log: %v\n", brand.CLIBinary, err)
		return 1
	}
	defer func() { f.Close() }()

	// The whole file is read: rotation caps it at 10 MiB.
	info, err := f.Stat()
	var data []byte
	if err == nil {
		data, err = io.ReadAll(io.NewSectionReader(f, 0, info.Size()))
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: cannot read the daemon log: %v\n", brand.CLIBinary, err)
		return 1
	}
	if _, err := stdout.Write(lastLines(data, lines)); err != nil || !follow {
		return 0
	}
	off := int64(len(data))
	for range time.Tick(logsPoll) {
		if cur, err := os.Stat(l.Log); err == nil {
			if open, err := f.Stat(); err == nil && !os.SameFile(open, cur) {
				// Rotated: finish the old file, then start the new one from its beginning.
				if _, err := io.Copy(stdout, io.NewSectionReader(f, off, 1<<62)); err != nil {
					return 0
				}
				if nf, err := os.Open(l.Log); err == nil {
					f.Close()
					f, off = nf, 0
				}
			} else if err == nil && cur.Size() < off {
				off = 0 // truncated in place
			}
		}
		n, err := io.Copy(stdout, io.NewSectionReader(f, off, 1<<62))
		off += n
		if err != nil {
			return 0 // output closed, like Ctrl-C ends it interactively
		}
	}
	return 0
}

// lastLines returns the last n lines of data as they are, the final newline included.
func lastLines(data []byte, n int) []byte {
	if n == 0 {
		return nil
	}
	end := len(data)
	if end > 0 && data[end-1] == '\n' {
		end--
	}
	for ; n > 0; n-- {
		i := bytes.LastIndexByte(data[:end], '\n')
		if i < 0 {
			return data
		}
		if n == 1 {
			return data[i+1:]
		}
		end = i
	}
	return data
}
