# go-dletter

[![CI](https://github.com/Xyloforge/go-dletter/actions/workflows/ci.yml/badge.svg)](https://github.com/Xyloforge/go-dletter/actions/workflows/ci.yml)

A file-backed dead-letter log for Go services. When an operation fails, `dletter` writes the payload to a local log file so it can be replayed later, with exponential backoff and a progress checkpoint so a restarted replay continues where it stopped.

```
go get github.com/Xyloforge/go-dletter
```

Requires **Go 1.24+**.

---

## Why

In any distributed system, operations fail transiently: database timeouts, downstream APIs being unavailable, network blips. Without a DLQ, those payloads are lost silently. With `dletter` you get:

- **Failed items written before `Log` returns**: the payload is written to the log file before the call returns (see [Durability and limits](#durability-and-limits)).
- **Retries with backoff**: `Replay` re-runs your handler with exponential backoff (capped at 30 s). You decide when to call it, e.g. from a ticker (see [Pattern: Retry Worker](#pattern-retry-worker)).
- **Permanent-failure tracking**: items that exhaust their retry budget move to a separate log for investigation.
- **Resumable replay**: a state file records the last processed line, so a restart doesn't reprocess everything from the beginning.

---

## Quick Start

```go
package main

import (
    "context"
    "encoding/json"
    "errors"
    "fmt"
    "log"
    "time"

    "github.com/Xyloforge/go-dletter/dletter"
)

type Order struct {
    ID  string `json:"id"`
    Qty int    `json:"qty"`
}

func main() {
    // 1. Create a logger.
    dlq, err := dletter.New("logs/orders.log",
        dletter.WithMaxSize(50),     // rotate at 50 MB
        dletter.WithMaxBackups(10),  // keep 10 rotated files
        dletter.WithMaxAge(30),      // delete backups older than 30 days
        dletter.WithCompress(false), // keep off: see Durability and limits
    )
    if err != nil {
        log.Fatal(err)
    }
    defer dlq.Close()

    // 2. Record a failure — any struct with json tags works.
    order := Order{ID: "ord-42", Qty: 5}
    if err := dletter.Log(dlq, order, errors.New("db timeout"), 1); err != nil {
        log.Printf("CRITICAL: DLQ write failed: %v", err)
    }

    // 3. Replay in the background.
    ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
    defer cancel()

    err = dlq.Replay(ctx, func(payload []byte) error {
        var o Order
        if err := json.Unmarshal(payload, &o); err != nil {
            return fmt.Errorf("corrupted payload: %w", err)
        }
        return saveOrder(o)
    }, dletter.ReplayOptions{
        MaxAttempts: 5,
        InitialWait: time.Second,
    })
    if err != nil {
        log.Printf("replay stopped: %v", err)
    }
}
```

A runnable version is in [cmd/example/main.go](cmd/example/main.go).

---

## API

### `dletter.New`

```go
func New(filename string, opts ...Option) (*Logger, error)
```

Creates a `Logger` that writes to `<filename>` (retry log) and `permanent-<filename>` (permanent-failure log) in the same directory. The directory is created if it does not exist.

**Options**

| Option | Default | Description |
|---|---|---|
| `WithMaxSize(mb int)` | 100 MB | Rotate when the active log reaches this size |
| `WithMaxBackups(n int)` | 5 | Maximum number of rotated backup files to keep |
| `WithMaxAge(days int)` | 14 | Delete backups older than this many days |
| `WithCompress(bool)` | false | Gzip-compress rotated backup files (causes duplicate replay delivery; see below) |
| `WithSyncWrites(bool)` | false | fsync after every `Log`/`LogPermanent` write and every replay checkpoint (see [Durability and limits](#durability-and-limits)) |

Rotation deletes backups beyond `WithMaxBackups` or older than `WithMaxAge` whether or not they have been replayed, so size them for the longest outage you need to cover.

---

### `dletter.Log`

```go
func Log[T any](l *Logger, data T, reason error, attempt int) error
```

Writes a failed item to the retry log. Thread-safe.

- `data` — any value with json tags. If it implements `Loggable`, its `AppendLog` method is used instead of `json.Marshal`.
- `reason` — the error that caused the failure.
- `attempt` — current attempt count (start at 1).

Each line written to disk is a JSON envelope:

```json
{"ts":1700000000,"attempt":1,"reason":"database timeout","payload":{...}}
```

---

### `dletter.Loggable` (optional)

```go
type Loggable interface {
    AppendLog(buf []byte) []byte
}
```

Optional interface for custom serialization that avoids `json.Marshal`. If your payload type implements `Loggable`, `Log` will use `AppendLog` instead of `json.Marshal`. See [Performance: Optional Custom Serialization](#performance-optional-custom-serialization) below.

---

### `(*Logger).Replay`

```go
func (l *Logger) Replay(ctx context.Context, handler Handler, opts ReplayOptions) error
```

Rotates the active log, then replays every backup file (oldest first). For each item:

1. If `MaxAttempts > 0` and `attempt >= MaxAttempts`, the item is moved to the permanent-failure log and the handler is not called.
2. Otherwise waits with exponential backoff: `initialWait × 2^attempt` (max 30 s + ≤10 % jitter).
3. Calls `handler(payload)`.
4. If `handler` returns an error, the item is written back to the retry log with an incremented attempt count.

A line that is not a valid entry is copied to the permanent-failure log as a JSON string instead of being dropped.

A checkpoint is saved after each item once its outcome is recorded, so a replay that is interrupted resumes where it left off. If a write fails (writing the item back, moving it to the permanent-failure log, or saving the checkpoint), `Replay` stops and returns the error, and the next `Replay` starts again at that item. An item can therefore reach the handler more than once: make handlers idempotent. If `ctx` is done, `Replay` returns `ctx.Err()`.

**`ReplayOptions`**

| Field | Description |
|---|---|
| `MaxAttempts int` | Move to permanent-failure log after this many attempts (0 = unlimited) |
| `InitialWait time.Duration` | Base duration for the first retry wait |

**`Handler`**

```go
type Handler func(payload []byte) error
```

Return `nil` on success, an error if the item still can't be processed (it is written back to the retry log for a later `Replay`).

---

### `dletter.LogPermanent`

```go
func LogPermanent[T any](l *Logger, data T, reason string) error
```

Writes a failed item to the permanent-failure log. Thread-safe.

- `data` — any value with json tags. If it implements `Loggable`, its `AppendLog` method is used instead of `json.Marshal`.
- `reason` — a human-readable cause of the permanent failure.

---

### `(*Logger).Close`

```go
func (l *Logger) Close() error
```

Flushes and closes both log file handles. Always call this (e.g. via `defer`) to avoid data loss.

---

### `(*Logger).Rotate`

```go
func (l *Logger) Rotate() error
```

Manually triggers rotation of the active retry log. Called automatically by `Replay`.

---

## Log File Layout

```
logs/
├── orders.log                        # active retry log (written by Log)
├── orders-2024-01-15T10-30-00.log.gz # rotated backup (replayed by Replay)
├── orders-2024-01-15T10-30-00.log.gz-state  # replay progress file (auto-deleted on success)
└── permanent-orders.log              # permanent-failure log (written by LogPermanent / Replay)
```

---

## Durability and limits

What the library does today, and where it stops:

- **Process crash**: `Log` and `LogPermanent` hand the line to the operating system before returning, so it survives the Go process crashing.
- **Power loss or OS crash**: by default writes are not `fsync`ed, so the most recent entries can be lost. With `WithSyncWrites(true)`, `Log`, `LogPermanent` and every replay checkpoint call `fsync` before returning, at the cost of one extra open/fsync/close per call. Only file contents are synced: the directory entry of a file created by rotation is not. If the `fsync` itself fails, the call returns an error even though the line may already be in the file.
- **Write errors during replay**: if writing an item back to the retry log, moving it to the permanent-failure log, or saving the checkpoint fails, `Replay` returns the error and does not move the checkpoint past that item. The next `Replay` handles it again (`TestReplay_WriteFailureKeepsCheckpoint`).
- **At-least-once delivery**: an item can reach your handler more than once: after a replay error as above, or when the process stops between your handler succeeding and the checkpoint being saved. Make handlers idempotent, for example keyed on an ID stored in the payload. `TestReplay_RestartBeforeCheckpoint` kills a replay process at exactly that point and shows a handler keyed on the payment ID applying each payment once.
- **Retention**: rotation deletes backups beyond `WithMaxBackups` or older than `WithMaxAge`, replayed or not.
- **Compression causes duplicate delivery**: with `WithCompress(true)` (off by default), lumberjack compresses each rotated file in a background goroutine, while `Replay` reads that same file right after rotating it. Usually a `.gz` copy is left behind after `Replay` has handled and deleted the `.log`, so the next `Replay` delivers those items again, and an item that keeps failing is written back once per copy. A half-written `.gz` can also make `Replay` return a read error until a later call. Leave compression off unless duplicates are acceptable; this is not fixed yet.
- **Single process**: one `Logger` per directory; concurrent use from several processes is not supported.

## Pattern: Retry Worker

Run `Replay` in a background goroutine that wakes up on a schedule:

```go
go func() {
    ticker := time.NewTicker(5 * time.Minute)
    defer ticker.Stop()
    for range ticker.C {
        ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
        if err := dlq.Replay(ctx, handler, opts); err != nil {
            log.Printf("replay: %v", err)
        }
        cancel()
    }
}()
```

---

## Performance: Optional Custom Serialization

By default, `Log` serializes your payload with `json.Marshal`. For most services this is perfectly fine.

If you're logging at very high throughput and `json.Marshal` allocation pressure shows up in profiles, implement the `Loggable` interface on your type. `Log` detects it at runtime and uses it automatically:

```go
func (o Order) AppendLog(buf []byte) []byte {
    buf = append(buf, `{"id":"`...)
    buf = append(buf, o.ID...)
    buf = append(buf, `","qty":`...)
    buf = strconv.AppendInt(buf, int64(o.Qty), 10)
    buf = append(buf, '}')
    return buf
}

// Same call — Log detects Loggable and uses AppendLog automatically.
dletter.Log(dlq, order, err, 1)
```

---

## Running Tests

```bash
make test             # run all tests
go test -race ./...   # what CI runs, after go vet
make bench            # run benchmarks with allocation stats
make example          # run the example application
```

---

## Alternatives

| Approach | Trade-off |
|---|---|
| Manual retry loops | No persistence — if the process crashes, in-flight items are lost |
| Message queues (Kafka, RabbitMQ, SQS) | Reliable, but require external infrastructure and operational overhead |
| `go-retryablehttp` | HTTP-only; no disk persistence, no dead-letter tracking |
| **dletter** | Single-binary, zero-infra, file-backed dead-letter log with backoff retries and resumable replay |

`dletter` is designed for services that need retry + persistence without adding a message broker to the stack.

---

## License

MIT
