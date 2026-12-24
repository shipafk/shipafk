# Performance

How the server's performance targets are measured, what one machine can show and what it
cannot, and where to write down your results.

## The measurements

```sh
go test -tags=perf -count=1 -v -timeout=10m ./test/perf
```

Run it as a normal user, not as root or Administrator, on a machine that is otherwise
quiet. It needs `go` and `git` on the PATH, and `ps` on macOS or PowerShell on Windows. Do
not add `-race`; the run refuses it.

It first prints the machine, the system and the load, and ends with one table of target,
median, p95, maximum and result. It is meant to take under two minutes with a warm Go build
cache. A first run also compiles the daemon for six platforms and takes longer.

A missed target fails the run and says by how much. Nothing is retried. If you run it
again, keep both results.

Everything runs on this machine: no hosted relay and no other server is contacted, and your
key store is not used.

## Method

Latencies are 200 samples each, after 10 uncounted ones, on a running daemon. The p95 is
the value that 95% of the samples are at or under.

The **emulated link** is 10 Mbit/s with 10 ms delay in each direction, so a round trip of
20 ms. It stands between the client and a relay on loopback. The daemon reaches that relay
directly. The relay is the relay's own code, served inside the test process.

| Measure | What is timed | Target |
|---|---|---|
| Terminal echo, relay | A line typed into a terminal until its answer arrives, over the emulated link. This is **not 4G**. | p95 ≤ 150 ms |
| Terminal echo, direct | The same over the daemon's TLS listener on loopback. There is no network delay, so a real network adds its round trip. | p95 ≤ 60 ms |
| Hook to event | From sending a hook call to the local endpoint until a connected device has the event. The agent is a stand-in, and the start of the hook command is not included. | p95 ≤ 300 ms |
| Approval to tool start | From the device sending its decision until the waiting hook call has the answer. The agent's own start of the tool is not included. | p95 ≤ 1 s |
| Reconnect | From cutting the connection until the client has connected again, attached the terminal and received an answer. The time a phone needs to notice a change of network is not included. | p95 ≤ 3 s |
| Daemon start | From starting the process until every module has started, with an existing database. | none |
| Idle memory | 200 samples of the resident memory, 50 ms apart, after 5 seconds of rest. The maximum is judged. | ≤ 60 MiB |
| Idle processor use | The average over the same window. | ≤ 1% of one core |
| File transfer | 3 downloads and 3 uploads of 4 MiB through the relay over the emulated link. The slowest is judged. In the p95 column is the rate that 95% of the transfers reached, which with three is the slowest; the maximum is the fastest. | ≥ 8 Mbit/s (80% of the link) |
| Binary size | The daemon built for Linux, macOS and Windows on amd64 and arm64, with `-trimpath` and without cgo. | ≤ 40 MiB each |

For daemon start and the idle footprint, the daemon is the test program running every
module of the daemon with every switch on, a loopback relay and no update check. Its master
key is a file in a temporary directory. The test program holds some test code that the
released daemon does not, so read these as slightly high.

## Relay capacity

The target is at least 5,000 concurrent pipes on a relay with 512 MB. The soak tool starts
the real relay program on loopback, opens the pipes, holds them and reads the relay
process's peak memory from the operating system.

```sh
go build -o relay ./cmd/relay
go build -tags=soak -o soak ./test/soak
./soak -relay ./relay --pipes 5000 --minutes 10
```

The run fails when a pipe does not open or drops, when the relay's peak is 400 MB
(400,000,000 bytes) or more, or when the peak cannot be read.

A run on a developer machine **does not prove** the 512 MB target. The proof is a check
before launch: copy the relay program and the soak tool to a real machine with 512 MB and
run the same command there. The tool's own memory shares that machine. If the system stops
either process for lack of memory, the run is invalid: it is neither a pass nor a result
about the relay.

A soak against a relay that is already deployed is not supported. A relay allows 20
connection attempts a minute for one server from one client address, so 5,000 pipes from one
machine would take about four hours, and the peak memory of a relay elsewhere cannot be
read by this tool. On its own loopback relay the tool names a trusted client address header
and gives every pipe its own address; the limit itself is unchanged.

## Not measured here

These need a phone, a real network or the hosted service, and are measured by hand:

- terminal echo through a relay in the same region on real 4G (≤ 150 ms p95);
- hook received until the push notification is shown (≤ 5 s p95);
- app cold start until the session list is filled (≤ 2.5 s p95);
- hosted wake, tap until connected (≤ 15 s p95);
- hosted provisioning, payment until the pairing code (≤ 120 s p95).

## Results

Machine and system:

Load before the run:

Date and commit:

| Measure | Target | Median | p95 | Maximum | Result |
|---|---|---|---|---|---|
| Terminal echo, relay (emulated link, 10 Mbit/s, 20 ms round trip, not 4G) | p95 ≤ 150 ms | | | | |
| Terminal echo, relay, same region, real 4G (by hand) | p95 ≤ 150 ms | | | | |
| Terminal echo, direct (loopback) | p95 ≤ 60 ms | | | | |
| Hook to event | p95 ≤ 300 ms | | | | |
| Approval decision to hook answer | p95 ≤ 1 s | | | | |
| Reconnect | p95 ≤ 3 s | | | | |
| Daemon start | no target | | | | |
| Daemon idle memory | ≤ 60 MiB | | | | |
| Daemon idle processor use | ≤ 1% of one core | | | | |
| File download through the relay | ≥ 8 Mbit/s | | | | |
| File upload through the relay | ≥ 8 Mbit/s | | | | |
| Daemon binary, linux/amd64 | ≤ 40 MiB | | | | |
| Daemon binary, linux/arm64 | ≤ 40 MiB | | | | |
| Daemon binary, darwin/amd64 | ≤ 40 MiB | | | | |
| Daemon binary, darwin/arm64 | ≤ 40 MiB | | | | |
| Daemon binary, windows/amd64 | ≤ 40 MiB | | | | |
| Daemon binary, windows/arm64 | ≤ 40 MiB | | | | |

| Relay capacity (on a 512 MB machine) | Pipes | Dropped | Peak memory | Result |
|---|---|---|---|---|
| 5,000 pipes for 10 minutes | | | | |
