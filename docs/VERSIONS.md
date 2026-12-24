# Versions

Every version below is exact. Nothing floats. A test (`test/versions_test.go`, tag `integration`) fails when a `go.mod` requirement or `tool` directive is missing here or carries another version.

## Toolchain

- Go 1.27.5 (go.mod, go.work; raised from 1.27.4 on 2026-12-12, D-53). Locked at M0.

## Core modules (SPEC 3.3), locked at M3 slice S01 on 2026-12-12 from the module proxy (latest stable)

- github.com/coder/websocket v1.8.16 (published 2026-12-04).
- github.com/creack/pty v1.1.24 (published 2024-10-31).
- github.com/flynn/noise v1.1.0 (latest stable, kept from M0, A-13).
- golang.org/x/crypto v0.61.0 (latest stable, published 2026-12-09). Raised from the M0 pin v0.60.0 because govulncheck v1.11.0 needs golang.org/x/tools v0.54.0, which needs golang.org/x/net v0.65.0, which needs golang.org/x/crypto v0.61.0.
- golang.org/x/sys v0.51.0 (latest stable, published 2026-12-02). Raised from v0.50.0: govulncheck v1.11.0 requires it.
- modernc.org/sqlite v1.64.0 (published 2026-12-01).
- rsc.io/qr v0.2.0 (published 2018-06-05).

## Database drivers (SPEC 3.3), locked at M26 slice S1 on 2026-12-24 (newest stable)

- github.com/jackc/pgx/v5 v5.13.0
- github.com/go-sql-driver/mysql v1.11.0

Modules the two drivers require, at the versions their own go.mod files name. `go get` adds to go.mod the ones it needs:

- github.com/jackc/pgpassfile v1.0.0
- github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761
- github.com/jackc/puddle/v2 v2.2.3
- filippo.io/edwards25519 v1.2.0
- github.com/klauspost/compress v1.19.2

## Default database images (F-26), locked at M26 slice S4 on 2026-12-24 (newest stable; MySQL: newest LTS)

- postgres:19.0
- mysql:9.7.4.1

## Dev tools (`tool` directives in go.mod), locked at S01 on 2026-12-12

- go tool staticcheck: honnef.co/go/tools/cmd/staticcheck, module honnef.co/go/tools v0.8.2 (tag 2026.2.2).
- go tool govulncheck: golang.org/x/vuln/cmd/govulncheck, module golang.org/x/vuln v1.11.0.

## Transitive modules (versions selected by the pinned modules' own go.mod files, DEPS-TRANSITIVE)

Tool-only (never linked into a binary under `cmd/`; S66a adds the check):

- golang.org/x/telemetry v0.0.0-20261209163622-71384a4e5764 (required by x/tools and x/vuln).
- golang.org/x/tools v0.54.0
- golang.org/x/mod v0.44.0
- golang.org/x/sync v0.25.0
- golang.org/x/exp/typeparams v0.0.0-20231108232855-2478ac86f678
- github.com/BurntSushi/toml v1.4.1-0.20240526193622-a339e1f7089c

Library (linked by the pinned libraries, checked with go list -deps for darwin, linux and windows):

- golang.org/x/net v0.65.0 (autocert, idna)
- golang.org/x/text v0.45.0
- modernc.org/libc v1.80.1
- modernc.org/mathutil v1.7.1
- modernc.org/memory v1.12.1
- github.com/dustin/go-humanize v1.1.0
- github.com/google/uuid v1.6.0
- github.com/mattn/go-isatty v0.0.24
- github.com/ncruces/go-strftime v1.1.0
- github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec
