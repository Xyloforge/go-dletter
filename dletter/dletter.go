package dletter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/valyala/fastjson"
	"gopkg.in/natefinch/lumberjack.v2"
)

// Logger manages two on-disk JSONL log files: a retry log for items that can
// still be retried, and a permanent-failure log for items that have exhausted
// their retry budget. Create one with [New].
type Logger struct {
	filename     string // retry log path
	deadFilename string // permanent-failure log path
	retryMu      sync.Mutex
	retryWriter  io.WriteCloser
	lastRotate   time.Time // guarded by retryMu
	deadMu       sync.Mutex
	deadWriter   io.WriteCloser
	pool         sync.Pool
	parserPool   fastjson.ParserPool

	// maxLineBytes is the longest line Replay can read back. lumberjack
	// refuses writes larger than the file size limit, so no line it wrote
	// is longer than that.
	maxLineBytes int

	syncWrites bool
	// syncFile flushes the named file to stable storage. It is a field so
	// tests can observe calls and inject failures.
	syncFile func(path string) error
}

// Envelope is the JSON structure written to disk for each failed item.
// It wraps the original payload with metadata (timestamp, attempt count, error reason).
type Envelope struct {
	Timestamp int64      `json:"ts"`
	Reason    string     `json:"reason"`
	Attempt   int        `json:"attempt"`
	Payload   RawPayload `json:"payload"`
}

// RawPayload is a raw JSON byte slice that implements [Loggable].
// It is used internally during replay to re-log payloads that still fail.
type RawPayload []byte

func (r RawPayload) AppendLog(buf []byte) []byte {
	return append(buf, r...)
}

func (r *RawPayload) UnmarshalJSON(data []byte) error {
	*r = append((*r)[0:0], data...)
	return nil
}

// Loggable is an optional interface for zero-allocation payload serialization.
// If a type passed to [Log] implements Loggable, its AppendLog method is used
// instead of [json.Marshal]. This is only necessary for high-throughput
// scenarios where GC pressure from json.Marshal is measurable.
type Loggable interface {
	AppendLog(buf []byte) []byte
}

func newWithWriter(retryWriter, deadWriter io.WriteCloser) *Logger {
	return &Logger{
		retryWriter:  retryWriter,
		deadWriter:   deadWriter,
		syncFile:     fsyncPath,
		maxLineBytes: maxLineBytes(defaultMaxSizeMB),
		pool: sync.Pool{
			New: func() any {
				b := make([]byte, 0, 1024)
				return &b
			},
		},
	}
}

// New creates a [Logger] that writes to filename (retry log) and
// "permanent-<basename>" (permanent-failure log) in the same directory.
// The directory is created if it does not exist. Use functional [Option]
// values to configure log rotation (size, backups, age, compression) and
// durability ([WithSyncWrites]).
func New(filename string, opts ...Option) (*Logger, error) {
	cfg := defaultConfig()
	for _, applyOpt := range opts {
		applyOpt(&cfg)
	}

	dir := filepath.Dir(filename)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create directory %s: %w", dir, err)
	}

	deadFilename := filepath.Join(dir, "permanent-"+filepath.Base(filename))
	l := newWithWriter(newRotatingFile(filename, cfg), newRotatingFile(deadFilename, cfg))
	l.filename = filename
	l.deadFilename = deadFilename
	l.syncWrites = cfg.syncWrites
	l.maxLineBytes = maxLineBytes(cfg.maxSizeMB)
	return l, nil
}

// maxLineBytes mirrors lumberjack's size limit: 0 or less means its default.
func maxLineBytes(maxSizeMB int) int {
	const megabyte = 1024 * 1024
	if maxSizeMB <= 0 {
		maxSizeMB = defaultMaxSizeMB
	}
	return maxSizeMB * megabyte
}

func newRotatingFile(filename string, cfg config) *lumberjack.Logger {
	return &lumberjack.Logger{
		Filename:   filename,
		MaxSize:    cfg.maxSizeMB,
		MaxBackups: cfg.maxBackups,
		MaxAge:     cfg.maxAgeDays,
		Compress:   cfg.compress,
	}
}

// Log writes a failed item to the retry log as a single JSON line.
// data can be any value: if it implements [Loggable], the zero-allocation
// AppendLog path is used; otherwise it is serialized with [json.Marshal].
// reason is the error that caused the failure, and attempt is the current
// retry count (starting at 1). Log is safe for concurrent use.
func Log[T any](l *Logger, data T, reason error, attempt int) error {
	if l == nil {
		return errors.New("logger is nil")
	}
	pBuf := l.pool.Get().(*[]byte)
	buf := (*pBuf)[:0]

	buf = append(buf, []byte(`{"ts":`)...)
	buf = strconv.AppendInt(buf, time.Now().Unix(), 10)
	buf = append(buf, []byte(`,"attempt":`)...)
	buf = strconv.AppendInt(buf, int64(attempt), 10)
	buf = append(buf, []byte(`,"reason":`)...)

	buf = append(buf, '"')
	buf = appendEscapedJSON(buf, reason.Error())
	buf = append(buf, '"')

	buf = append(buf, []byte(`,"payload":`)...)
	if loggable, ok := any(data).(Loggable); ok {
		buf = loggable.AppendLog(buf)
	} else {
		b, err := json.Marshal(data)
		if err != nil {
			*pBuf = buf[:0]
			l.pool.Put(pBuf)
			return fmt.Errorf("dletter: marshal payload: %w", err)
		}
		buf = append(buf, b...)
	}
	buf = append(buf, []byte("}\n")...)

	l.retryMu.Lock()
	err := l.writeLine(l.retryWriter, l.filename, buf)
	l.retryMu.Unlock()

	*pBuf = buf[:0]
	l.pool.Put(pBuf)
	return err
}

// LogPermanent writes a failed item to the permanent-failure log as a single
// JSON line. data can be any value: if it implements [Loggable], the
// zero-allocation AppendLog path is used; otherwise it is serialized with
// [json.Marshal]. reason is the human-readable cause of the permanent failure.
// Safe for concurrent use.
func LogPermanent[T any](l *Logger, data T, reason string) error {
	if l == nil {
		return errors.New("logger is nil")
	}
	pBuf := l.pool.Get().(*[]byte)
	buf := (*pBuf)[:0]

	buf = append(buf, []byte(`{"ts":`)...)
	buf = strconv.AppendInt(buf, time.Now().Unix(), 10)
	buf = append(buf, []byte(`,"reason":`)...)

	buf = append(buf, '"')
	buf = appendEscapedJSON(buf, reason)
	buf = append(buf, '"')

	buf = append(buf, []byte(`,"payload":`)...)
	if loggable, ok := any(data).(Loggable); ok {
		buf = loggable.AppendLog(buf)
	} else {
		b, err := json.Marshal(data)
		if err != nil {
			*pBuf = buf[:0]
			l.pool.Put(pBuf)
			return fmt.Errorf("dletter: marshal payload: %w", err)
		}
		buf = append(buf, b...)
	}
	buf = append(buf, []byte("}\n")...)

	l.deadMu.Lock()
	err := l.writeLine(l.deadWriter, l.deadFilename, buf)
	l.deadMu.Unlock()

	*pBuf = buf[:0]
	l.pool.Put(pBuf)
	return err
}

// writeLine writes one encoded line to w and, when sync writes are enabled,
// flushes the file at path before returning. The caller must hold the mutex
// that guards w, so no other write (or rotation) can happen in between.
func (l *Logger) writeLine(w io.Writer, path string, line []byte) error {
	if _, err := w.Write(line); err != nil {
		return fmt.Errorf("dletter: write: %w", err)
	}
	if !l.syncWrites {
		return nil
	}
	if err := l.syncFile(path); err != nil {
		return fmt.Errorf("dletter: fsync %s: %w", path, err)
	}
	return nil
}

// fsyncPath flushes the named file's data to stable storage.
//
// lumberjack does not expose its file handle, so the file is opened again.
// fsync flushes the file (the inode), not one descriptor, so this also
// flushes what was written through lumberjack's handle. It is opened
// write-only because Windows needs write access to flush a file.
func fsyncPath(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	syncErr := f.Sync()
	closeErr := f.Close()
	return errors.Join(syncErr, closeErr)
}

// Close flushes and closes both the retry and permanent-failure log file
// handles. Always call this (e.g. via defer) to avoid data loss.
func (l *Logger) Close() error {
	l.retryMu.Lock()
	defer l.retryMu.Unlock()
	l.deadMu.Lock()
	defer l.deadMu.Unlock()

	errs := make([]error, 0, 2)
	if l.retryWriter != nil {
		errs = append(errs, l.retryWriter.Close())
	}
	if l.deadWriter != nil {
		errs = append(errs, l.deadWriter.Close())
	}

	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	return nil
}

const hexChars = "0123456789abcdef"

func appendEscapedJSON(buf []byte, s string) []byte {
	for i := 0; i < len(s); {
		c := s[i]
		if c >= 0x80 {
			// Non-ASCII: validate and pass through the full UTF-8 sequence.
			// utf8.DecodeRuneInString returns RuneError+size=1 for invalid bytes.
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				buf = append(buf, `\ufffd`...)
			} else {
				buf = append(buf, s[i:i+size]...)
			}
			i += size
			continue
		}
		i++
		switch c {
		case '"':
			buf = append(buf, `\"`...)
		case '\\':
			buf = append(buf, `\\`...)
		case '\n':
			buf = append(buf, `\n`...)
		case '\r':
			buf = append(buf, `\r`...)
		case '\t':
			buf = append(buf, `\t`...)
		case '\b':
			buf = append(buf, `\b`...)
		case '\f':
			buf = append(buf, `\f`...)
		default:
			if c < 0x20 {
				// Remaining control characters: \u00XX
				buf = append(buf, '\\', 'u', '0', '0', hexChars[c>>4], hexChars[c&0xf])
			} else {
				buf = append(buf, c)
			}
		}
	}
	return buf
}

// Rotate manually triggers rotation of the active retry log. This is called
// automatically by [Logger.Replay] before processing backup files.
func (l *Logger) Rotate() error {
	l.retryMu.Lock()
	defer l.retryMu.Unlock()

	r, ok := l.retryWriter.(rotator)
	if !ok {
		return errors.New("underlying writer does not support rotation")
	}
	waitForNextMillisecond(l.lastRotate)
	err := r.Rotate()
	l.lastRotate = time.Now()
	return err
}

// waitForNextMillisecond sleeps until the wall clock is past the millisecond
// of last. lumberjack names backups by millisecond, so a second rotation in
// the same millisecond would rename the new file over the previous backup and
// delete its unreplayed items. This happens when Replay is called again right
// after it returned an error. Rotations that lumberjack starts by itself when
// the file reaches its size limit are not covered.
func waitForNextMillisecond(last time.Time) {
	if last.IsZero() {
		return
	}
	next := last.Truncate(time.Millisecond).Add(time.Millisecond)
	if d := time.Until(next); d > 0 {
		time.Sleep(d)
	}
}

// rotator is implemented by *lumberjack.Logger and by test writers that wrap it.
type rotator interface {
	Rotate() error
}
