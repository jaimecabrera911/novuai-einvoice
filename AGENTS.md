# Repository Guidelines

## Project Overview

`novu-einvoice` is a single-binary Go CLI that ingests DIAN e-invoice XML files
dropped by an ERP, authenticates against Azure B2C (`client_credentials`), POSTs
each document to the facturae.com.co emission API, downloads the authorised PDF,
writes JSON audit artifacts, and classifies the XML into `processed/` or
`error/`. It supports two triggers over one shared engine: a continuous
directory watcher and on-demand terminal commands.

## Architecture & Data Flow

```mermaid
flowchart LR
  ERP[ERP] -->|XML| IN[watch_directory]
  IN --> W[watcher: poll 1s]
  CLI[cli: process --file/--all, interactive] --> P
  W --> P[processor.Process]
  P -->|sha256 gate| L[(logs/ledger.jsonl)]
  P -->|POST token| A[auth: B2C cache]
  P -->|POST envieDocumento| E[emission API]
  E -->|urlPdf| P
  P --> PDF[pdf_output_directory]
  P --> ART[logs/*_response/_error/_ambiguous.json]
  P --> PR[processed_directory]
  P --> ER[error_directory]
```

Layer boundaries:

- `internal/cli` and `internal/watcher` are **triggers only**: flag parsing,
  reporting, iteration and cooldown. Zero business rules.
- `internal/processor.Process` is the only place that decides outcomes for a
  file, and it never returns an `error`: every verdict is a `Result`.
- `internal/api` owns the HTTP contract and the error taxonomy; `internal/auth`
  owns token lifecycle; `internal/ledger` owns the sha256 gate; `internal/fsx`
  owns every disk mutation.

Hard invariants (violating any of these is a defect, not a preference):

1. **The emission POST is not idempotent.** Never resend when the outcome is
   unknown. Timeouts, resets, HTTP 500 and unreadable 200 bodies are
   `*api.AmbiguousError` → quarantine (`error_directory` + `_ambiguous.json`),
   critical warning, no retry.
2. **The ledger is the only gate before a POST.** A hash recorded as
   `authorized` must never be POSTed again; replay only re-does PDF/move. The
   ledger is appended *before* the XML is moved, so a failed move cannot cause a
   duplicate invoice. Replay must also **reuse an existing
   `pdf/{id}_{base}.pdf`** instead of downloading it again (artifacts are written
   through `.part`+rename, so an existing file is complete).
3. **All moves go through `fsx.Move`.** It is collision-safe (`_2`, `_3`) and
   falls back to copy+fsync+delete when `rename` fails (EXDEV, SMB, existing
   destination). Never overwrite evidence.
4. **Processing is sequential.** One file at a time, FIFO by mtime. Token cache
   and ledger need no single-flight or cross-worker locking; do not add workers
   without re-auditing both.
5. **A 0-byte file is never sendable.** `fsx.WaitStable` fails after
   `EmptyGrace` (1 s) with a message naming the cause, and the XML stays put:
   an empty file is a failed copy, and moving it to `error/` would destroy the
   evidence. Never relax the size>0 requirement without re-checking that path.
6. **`Result.Left == true` means the file stays in `watch_directory`.** The
   watcher replies with an exponential cooldown (15 s → 10 min). Any other path
   must have moved the file.

## Key Directories

| Path | Purpose |
| --- | --- |
| `cmd/novu-einvoice/` | `main`: `os.Exit(cli.Run(os.Args[1:], os.Stdout, os.Stderr))` |
| `internal/cli/` | Commands (`start`, `process`, `list`, `interactive`, `help`), `--config` extraction, exit codes, console report |
| `internal/watcher/` | Polling loop, `seen` state, per-file retry cooldown |
| `internal/processor/` | Engine (`Process`, `ProcessAll`, `ResolveFile`, `Candidates`, `PendingPDFs`/`FetchPDF`) and `ParseFe` XML validation |
| `internal/api/` | `Emit`, `DownloadPDF` (own `PDFWait` budget), `URLExpiry`, `BusinessError`/`RetryableError`/`AmbiguousError`/`UnauthorizedError` |
| `internal/auth/` | B2C `Provider` with in-memory token cache (`TokenSkew = 60s`) |
| `internal/ledger/` | Append-only JSONL keyed by sha256 |
| `internal/fsx/` | `WaitStable` (`EmptyGrace`=1s, diagnostics for size-vs-mtime churn), `Move`, `UniquePath`, `WriteUnique`, `SafeName`, `ListXML` |
| `internal/config/` | Strict load, env overrides, defaults, validation, path resolution |
| `examples/` | `fe-example.xml`: redacted `<Fe>` fixture, valid but not emitable; guarded by `TestExampleXMLIsWellFormed` |

## Development Commands

```bash
go build -o bin/novu-einvoice.exe ./cmd/novu-einvoice   # build for the host
go run ./cmd/novu-einvoice list                         # run without building
go vet ./...                                            # static checks
go test ./...                                           # full suite (~15 s)
go test ./internal/processor/ -run TestProcessSuccess -v # one test
gofmt -l .                                              # must print nothing
./bin/novu-einvoice.exe help

# Cross-compilation: one script per shell wraps the three commands below
./build.ps1                                            # all targets (Windows)
sh build.sh                                            # all targets (Linux/macOS)

# Or one command per target (pure Go, no cgo)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/novu-einvoice.exe ./cmd/novu-einvoice
CGO_ENABLED=0 GOOS=linux   GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/novu-einvoice-linux-amd64 ./cmd/novu-einvoice
CGO_ENABLED=0 GOOS=linux   GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/novu-einvoice-linux-arm64 ./cmd/novu-einvoice
```

Smoke-test without credentials:

```bash
cp config.example.json config.json   # fill client_id/client_secret or use NOVU_* env
./bin/novu-einvoice.exe process --all --dry-run
```

## Code Conventions & Common Patterns

- **Never commit invoice data.** Runtime dirs are ignored per-content
  (`in/*` + `!in/.gitkeep`): a directory-level ignore would make the `.gitkeep`
  itself invisible. `examples/fe-example.xml` is the only XML in git and must
  stay redacted — its test fails if real NITs, names or bank accounts reappear.
- **Shell scripts stay LF.** `.gitattributes` pins `*.sh text eol=lf`: a CRLF
  checkout makes `sh build.sh` fail with `$'\r': command not found`. Never
  commit a `.sh` written by a CRLF editor without normalising it.
- **Stdlib only.** `go.mod` has no `require` and there is no `go.sum`. Adding a
  dependency is an architecture decision, not a convenience.
- **Auth vs file failures.** `*api.UnauthorizedError` (401 even after the token
  refresh) and `*auth.Error` set `Result.AuthFailure` and `Result.Left`: the XML
  stays queued because the problem is not the document, and the CLI exits `3`.
  Never move those files to `error_directory`.
- **`statusMessage` is first-class evidence.** On a 200 the processor copies
  `Emission.StatusMessage` into `Result.StatusMessage`, logs it as `status=…`,
  the console prints its own `status=` line, and the ledger persists it under
  `status_message` so a replay can show it without calling the API. Do not drop
  this field when touching `Emission`, `Result` or `ledger.Entry`.
- **Business rejection text.** The live API answers `200` + `succeeded:false`
  with `reasonMessage`/`statusMessage` null and the text in `reason`, plus
  `messages:[null]`. Use `(*api.BusinessError).Message()` (reasonMessage →
  statusMessage → reason → first non-null message) and keep the raw body in the
  artifact instead of inlining JSON into the message.
- **Typed errors, never string matching.** Classify with `errors.As` against
  `*api.BusinessError`, `*api.RetryableError`, `*api.AmbiguousError`,
  `*api.UnauthorizedError`, `*auth.Error`. New failure modes need a new type,
  not a new substring check.
- **Retry arithmetic:** `backoff(attempt) = min(500ms<<attempt, 8s)`;
  `max_retries` counts *extra* attempts (0 → exactly one POST); `Retry-After` is
  honored only when ≤ 8 s; a 401 refresh is not charged to `max_retries`.
- **The PDF appears late.** The issuer publishes the comprobante seconds after
  the `200`, so `404 NoSuchKey` on `urlPdf` is retryable inside `PDFWait`
  (`pdf_wait_seconds`, 0 = one attempt, capped at 12 attempts); `403`
  (policy/signature/expiry) is terminal, and a URL whose `Expires` already
  passed is never requested. Never fold the PDF budget into `max_retries`, which
  governs the non-idempotent POST.
- **Missing comprobantes are recoverable without the XML.** `PendingPDFs`
  derives the pending set from the ledger (`authorized` + `url_pdf`) plus the
  absence of `pdf/{id}_{base}.pdf`; `pdf --pending` repairs it inside the 1-hour
  signature window. Do not add a `pdf_pending` ledger field: it would be a
  second source of truth that can drift.
- **Connectivity proof:** the emission request is wrapped in
  `httptrace.ClientTrace{GotConn}`. Error before `GotConn` → retryable; after →
  ambiguous. Keep that wrapper on any new POST.
- **Config changes require three edits:** struct field + validation rule +
  `config.example.json`. Unknown keys fail on purpose (`DisallowUnknownFields`),
  and relative paths resolve against the config file's directory, never CWD.
- **No global state.** Everything is injected through `processor.Deps` /
  constructor arguments; the only interface is `api.TokenSource` (the seam used
  by tests). Prefer concrete types elsewhere.
- **Console decoration is gated, never unconditional.** All presentation lives
  in `internal/cli/console.go` (`console` + `styler`) and
  `internal/cli/loghandler.go`. Decoration turns on only for a real TTY
  (`decorationSupported`: `*os.File` + `NO_COLOR`/`TERM=dumb` off; Windows also
  flips `ENABLE_VIRTUAL_TERMINAL_PROCESSING` via a lazy `kernel32` call).
  Piped output and `bytes.Buffer` stay plain ASCII. Pad text **before** colouring
  (`pad()` then `st.paint`) or ANSI bytes break column alignment. Tests assert
  bytes with `con.st.enabled = true`; never assert raw ANSI through a buffer
  without forcing it.
- **Progress spinner** (`internal/cli/progress.go`): the processor reports
  `processor.Step`s through the optional `Deps.Progress`; the CLI turns them
  into one live line with plain-language labels. It exists only on a real TTY
  (nil `*spinner` is a no-op), draws nothing for operations under 100 ms, and
  every print must come after `spin.halt()`. `StepDone` is emitted by
  `finish()`, so every return path of `Process` clears the line.
- **Logging:** `log/slog` via `colorHandler` (one line: `HH:MM:SS LEVEL msg k=v`)
  to stderr for diagnostics;
  operator-facing results to stdout via `cli.printResult`/`printSummary`.
  Spanish for user-visible strings, English for code, comments and docs.
- **Naming:** packages lowercase and single-purpose; `Status`/`State` string
  enums; filenames mirror the type they hold. Console tags: `[OK  ]`, `[FAIL]`,
  `INVÁLIDO`, `!` for warnings.
- **Artifact names:** `{id}_response.json`, `{basename}_error.json`,
  `{basename}_ambiguous.json`, `{id}_{basename}.pdf`; always through
  `fsx.SafeName` + `fsx.WriteUnique`.
- **Exit codes are a contract:** `0` ok, `1` any file failed (a batch never
  aborts early), `2` usage/config, `3` unrecoverable auth. Tests pin them, and
  `go run` masks them as `1` — never verify exit codes through `go run`.

## Important Files

- `cmd/novu-einvoice/main.go` — process entry point.
- `internal/cli/cli.go` — command surface, wiring of all collaborators, exit codes.
- `internal/processor/candidates.go` — read-only view for `list` (ledger + XML
  validation, no auth/POST/moves); keep it deriving state from the same
  primitives as `Process` so the two never disagree.
- `internal/processor/processor.go` — the engine; read the ordering comment
  (ledger → response JSON → PDF → move) before changing it.
- `internal/api/api.go` — HTTP contracts and the retry/quarantine switch; the
  package doc comment is the policy statement.
- `internal/auth/auth.go` — token endpoint query params (`p`, `saasTenantId`,
  `apiKey`) and form body.
- `internal/fsx/fsx.go` — stability detection and safe moves.
- `config.example.json` — canonical shape; `config.json` is git-ignored.
- `README.md` — operator guide (commands, exit codes, Task Scheduler).

## Runtime/Tooling Preferences

- Go **1.25.4**, module `novuai-einvoice`; primary target windows/amd64, no cgo.
- Single self-contained `.exe`; runtime directories are created on startup.
- `config.json` holds secrets → never commit; prefer `NOVU_CLIENT_SECRET` in
  shared environments.
- Deployment: Windows Task Scheduler at logon with stdout redirected to
  `logs\stdout.log` (see README). No native Windows service and no PowerShell
  installer on purpose.
- Polling (not `fsnotify`) is intentional: ERP drops arrive on SMB/Azure Files
  where filesystem events do not fire.

## Testing & QA

- Frameworks: stdlib `testing` only, with `net/http/httptest` and `t.TempDir()`.
  No network calls, no golden files, no mocks of our own interfaces (only
  `fakeTokens` for `api.TokenSource`).
- Run everything with `go vet ./... && go test ./...`; formatting gate is
  `gofmt -l .` (empty output).
- Coverage that must stay green when touching the engine:
  `TestProcessSuccessThenLedgerReplay` (no second POST, PDF + response artifact,
  move to processed), `TestProcessRejectedGoesToErrorDir`,
  `TestProcessAmbiguousQuarantinesWithoutResend` (exactly one request),
  `TestProcessMalformedXMLNeverCallsAPI`, `TestProcessPDFFailureStillMovesToProcessed`,
  plus the API tests for 401 refresh, 503 retry, 500 ambiguity, dial-error
  retry, reason-only rejections (`messages:[null]`), the PDF classification
  (404 retried, 403 terminal, expired link never fetched) and the console
  decoration/alignment tests in `internal/cli/console_test.go`.
- Tests must stay fast: stability windows are set to 5 ms in tests, timeouts
  ≤ 3 s. Never introduce real sleeps above a second; inject `sleep` where a
  backoff would be exercised.
- Console/CLI behavior is pinned by `internal/cli/cli_test.go` (dry-run output,
  `list`/`--names`, usage errors, exit codes); `internal/config/config_test.go` pins strict
  decoding, env precedence and path resolution.
