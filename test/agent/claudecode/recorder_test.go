//go:build agent

package claudecode

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Files the rig and the recorder share, all in the rig's record folder.
const (
	callsFile   = "calls.jsonl"  // one hookCall per line, appended by the recorder
	repliesFile = "replies.json" // event name to recorderSpec, written before the start
	stopFile    = "stop"         // its presence ends every recorder that is still waiting
	replyPrefix = "reply-"       // reply-<call id>: the answer of a hookReply.answer
)

const recorderPoll = 50 * time.Millisecond

// hookReply says what the hook of one event does. The zero value records the event and
// replies "{}", which leaves every decision to the agent; so does an event with no entry.
type hookReply struct {
	// output is printed on stdout. Empty means "{}".
	output string
	// wait holds the hook that long before it replies. The hook's timeout in the settings
	// file is raised when the wait needs it.
	wait time.Duration
	// exit, when not zero, makes the hook record the event and then fail with this exit
	// code without printing a reply.
	exit int
	// program replaces the recorder as the hook's command for this event, for example by a
	// path that does not exist. Such an event is not recorded and the other fields are
	// not used.
	program string
	// answer, when set, builds the reply from the event and replaces output. It runs in the
	// test process on a goroutine of the rig, so it may use t.Log but not t.FailNow.
	answer func(event json.RawMessage) string
}

// recorderSpec is the part of a hookReply the recorder process needs.
type recorderSpec struct {
	Output string        `json:"output,omitempty"`
	Wait   time.Duration `json:"wait,omitempty"`
	Exit   int           `json:"exit,omitempty"`
	Ask    bool          `json:"ask,omitempty"`
}

// hookCall is one run of the recorder. Name is the event the hook was registered for,
// Time is when the recorder had read the event and Event is what it read.
type hookCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Time  time.Time       `json:"time"`
	Event json.RawMessage `json:"event"`
}

// recordHook is the hook process. Its arguments are the record folder and the event name.
// Its errors never hold any part of the event or of the reply.
func recordHook(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "recorder: want a folder and an event name")
		return 2
	}
	dir, name := args[0], args[1]
	code, err := record(dir, name, os.Stdin, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "recorder: %s: %v\n", name, err)
		return 1
	}
	return code
}

func record(dir, name string, in io.Reader, out io.Writer) (int, error) {
	event, err := io.ReadAll(in)
	if err != nil {
		return 0, errors.New("cannot read the event")
	}
	now := time.Now()
	call := hookCall{ID: fmt.Sprintf("%d-%d", os.Getpid(), now.UnixNano()), Name: name, Time: now, Event: event}
	if !json.Valid(event) { // keep what arrived, as a JSON string
		if call.Event, err = json.Marshal(string(event)); err != nil {
			return 0, errors.New("cannot keep the event")
		}
	}
	line, err := json.Marshal(call)
	if err != nil {
		return 0, errors.New("cannot encode the record")
	}
	if err := appendLine(filepath.Join(dir, callsFile), line); err != nil {
		return 0, err
	}

	data, err := os.ReadFile(filepath.Join(dir, repliesFile))
	if err != nil {
		return 0, err
	}
	var specs map[string]recorderSpec
	if err := json.Unmarshal(data, &specs); err != nil {
		return 0, errors.New("cannot decode the replies")
	}
	spec := specs[name]

	output := spec.Output
	replyPath := filepath.Join(dir, replyPrefix+call.ID)
	until := now.Add(spec.Wait)
	for {
		ready := !time.Now().Before(until)
		if ready && spec.Ask {
			answer, err := os.ReadFile(replyPath)
			switch {
			case err == nil:
				output = string(answer)
			case errors.Is(err, fs.ErrNotExist):
				ready = false
			default:
				return 0, err
			}
		}
		if ready {
			break
		}
		if stopped(dir) {
			return 0, errors.New("the rig closed while the hook was waiting")
		}
		time.Sleep(recorderPoll)
	}

	if spec.Exit != 0 {
		fmt.Fprintln(os.Stderr, "recorder: told to fail")
		return spec.Exit, nil
	}
	if output == "" {
		output = "{}"
	}
	if _, err := io.WriteString(out, output); err != nil {
		return 0, errors.New("cannot print the reply")
	}
	return 0, nil
}

// stopped reports that the rig has closed, or that its folder is gone.
func stopped(dir string) bool {
	if _, err := os.Stat(dir); err != nil {
		return true
	}
	_, err := os.Stat(filepath.Join(dir, stopFile))
	return err == nil
}

// appendLine adds line and a newline with one write, so that concurrent hooks do not mix.
func appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(line, '\n'))
	return errors.Join(werr, f.Close())
}

// readCalls returns the recorded calls in the order they were written. A last line that is
// still being written is left for the next read.
func readCalls(dir string) ([]hookCall, error) {
	data, err := os.ReadFile(filepath.Join(dir, callsFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var calls []hookCall
	for {
		line, rest, complete := bytes.Cut(data, []byte{'\n'})
		if !complete {
			return calls, nil
		}
		var c hookCall
		if err := json.Unmarshal(line, &c); err != nil {
			return nil, fmt.Errorf("record %d cannot be decoded", len(calls)+1)
		}
		calls = append(calls, c)
		data = rest
	}
}

// writeReply publishes the answer to one call; the rename makes it appear whole.
func writeReply(dir, id, output string) error {
	tmp := filepath.Join(dir, "tmp-"+id)
	if err := os.WriteFile(tmp, []byte(output), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, replyPrefix+id))
}
