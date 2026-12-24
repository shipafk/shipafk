# Fuzzing

Six targets throw random input at what reads bytes from outside. Each one lives next to the
code it tests, in `fuzz_test.go`.

| Target | Package | What must hold |
|---|---|---|
| `FuzzHandshake` | `internal/transport/noise` | A changed message 1 or 2 never succeeds; a payload opens a session only for the paired device or the live pairing token |
| `FuzzFrames` | `internal/transport/frame` | A frame that decodes encodes to the same bytes; anything else is a frame error |
| `FuzzProof` | `internal/proof` | A changed proof, params or method is never accepted; a proof works once |
| `FuzzPairing` | `internal/pairing` | An accepted string has every required value and survives a rebuild |
| `FuzzEnvelope` | `internal/rpc` | No handler runs for a caller without the right to it; every answer is a valid response |
| `FuzzHookRequest` | `internal/hook` | The handler runs only with the session's token; the token is never logged |

Every target also fails on a panic, on an input that takes more than 30 seconds and on an
input that allocates far more memory than its size explains.

The starting inputs run as normal tests with `go test ./...`, so CI needs nothing extra. No
target needs a network or a key store. The keys in the inputs are throwaway test keys.

## Ten minutes each, all at once

Run from the repository root. Six runs share the machine, so each gets two workers; raise
`-parallel` if you have more than 12 cores.

macOS and Linux:

```sh
run() { go test -run='^$' -fuzz="^$1\$" -fuzztime=10m -parallel=2 "$2" > "fuzz-$1.log" 2>&1 || echo "FINDING: $1, see fuzz-$1.log"; }
run FuzzHandshake   ./internal/transport/noise &
run FuzzFrames      ./internal/transport/frame &
run FuzzProof       ./internal/proof &
run FuzzPairing     ./internal/pairing &
run FuzzEnvelope    ./internal/rpc &
run FuzzHookRequest ./internal/hook &
wait
```

Windows (PowerShell):

```powershell
$targets = @{
  FuzzHandshake = './internal/transport/noise'; FuzzFrames = './internal/transport/frame'
  FuzzProof = './internal/proof'; FuzzPairing = './internal/pairing'
  FuzzEnvelope = './internal/rpc'; FuzzHookRequest = './internal/hook'
}
$runs = foreach ($t in $targets.GetEnumerator()) {
  Start-Process go -PassThru -NoNewWindow -RedirectStandardOutput "fuzz-$($t.Key).log" -ArgumentList `
    'test', '-run=^$', "-fuzz=^$($t.Key)$", '-fuzztime=10m', '-parallel=2', $t.Value
}
$runs | Wait-Process
Select-String -Path fuzz-*.log -Pattern '^--- FAIL'
```

Delete the `fuzz-*.log` files afterwards. Inputs that reach new code are kept in
`$(go env GOCACHE)/fuzz`, so a later run starts from them. `go clean -fuzzcache` drops them.

## When there is a finding

1. Go stops that target, shrinks the input and writes it to
   `<package>/testdata/fuzz/<Target>/<name>`. The log names the file.
2. Keep the file. Run it again on its own:

   ```sh
   go test -run='^FuzzHandshake$/<name>' ./internal/transport/noise
   ```

3. Report it: the target, the failure message and the contents of the input file. If it
   could be used against a running server, follow `SECURITY.md` instead of opening a public
   issue.
4. Fix it in a change of its own, and commit the input file with the fix. From then on it
   runs as a normal test. Committed without the fix it fails CI.
