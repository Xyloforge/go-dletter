package dletter

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// ReplayOptions configures the behavior of the replay mechanism.
type ReplayOptions struct {
	MaxAttempts int
	InitialWait time.Duration
}

// Handler defines a callback matching each log item parsed out.
type Handler func(payload []byte) error

// Replay rotates the active retry log, then hands every item in the rotated
// backup files (oldest first) to handler, after an exponential backoff wait.
//
// An item whose handler fails is written back to the retry log with its
// attempt count increased. An item that has reached opts.MaxAttempts is moved
// to the permanent-failure log without calling handler. A line that is not a
// valid entry is copied to the permanent-failure log as a JSON string.
//
// Progress is saved in a checkpoint file next to each backup after every item.
// If writing an item back, moving it to the permanent-failure log, or saving
// the checkpoint fails, Replay stops and returns the error without moving the
// checkpoint past that item, so the next call handles it again. Delivery is
// therefore at-least-once: handlers must be idempotent.
//
// If ctx is done, Replay returns ctx.Err() unwrapped.
func (l *Logger) Replay(ctx context.Context, handler Handler, opts ReplayOptions) error {
	if err := l.Rotate(); err != nil {
		return fmt.Errorf("failed to rotate active log: %w", err)
	}

	backups, err := l.backupFiles()
	if err != nil {
		return err
	}

	payloadBuf := make([]byte, 0, 1024)

	for _, backupPath := range backups {
		if err := l.replayFile(ctx, backupPath, handler, opts, &payloadBuf); err != nil {
			return err
		}
	}

	return nil
}

// replayFile replays one backup file from its checkpoint and deletes the
// backup and its checkpoint once every line has been handled.
func (l *Logger) replayFile(ctx context.Context, path string, handler Handler, opts ReplayOptions, payloadBuf *[]byte) error {
	rc, err := openBackup(path)
	if err != nil {
		return fmt.Errorf("dletter: open backup: %w", err)
	}

	cp, err := openCheckpoint(path, l.syncWrites)
	if err != nil {
		_ = rc.Close() // read-only; the open error is the one to report
		return err
	}

	replayErr := l.replayLines(ctx, rc, cp, handler, opts, payloadBuf)
	// Close before removing (Windows cannot delete open files). When replay
	// already failed, its error is the one returned; a close error then adds
	// nothing the caller can act on, because the checkpoint was not advanced
	// past the failed item either way.
	closeErr := errors.Join(rc.Close(), cp.close())
	if replayErr != nil {
		if replayErr == ctx.Err() {
			return replayErr
		}
		return fmt.Errorf("dletter: replay %s: %w", filepath.Base(path), replayErr)
	}
	if closeErr != nil {
		return fmt.Errorf("dletter: close %s: %w", filepath.Base(path), closeErr)
	}
	return removeReplayed(path, cp.path)
}

// replayLines handles every line of r from the checkpoint on, saving the
// checkpoint after each line whose outcome has been recorded. It returns
// ctx.Err() unwrapped when ctx is done.
func (l *Logger) replayLines(ctx context.Context, r io.Reader, cp *checkpoint, handler Handler, opts ReplayOptions, payloadBuf *[]byte) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(nil, l.maxLineBytes) // the default limit is 64 KiB
	for line := int64(0); scanner.Scan(); line++ {
		if line < cp.next {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := l.replayLine(ctx, scanner.Bytes(), handler, opts, payloadBuf); err != nil {
			if err == ctx.Err() {
				return err
			}
			return fmt.Errorf("line %d: %w", line+1, err)
		}
		if err := cp.save(line + 1); err != nil {
			return fmt.Errorf("save checkpoint after line %d: %w", line+1, err)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read: %w", err)
	}
	return nil
}

// replayLine handles one line. It returns nil only once the item's outcome
// is recorded: handled, written back to the retry log, or moved to the
// permanent-failure log.
func (l *Logger) replayLine(ctx context.Context, raw []byte, handler Handler, opts ReplayOptions, payloadBuf *[]byte) error {
	e, ok := l.parseEntry(raw, opts.MaxAttempts, payloadBuf)
	if !ok {
		return l.quarantine(raw)
	}

	if e.exhausted {
		if err := LogPermanent(l, RawPayload(e.payload), e.reason); err != nil {
			return fmt.Errorf("move to permanent log: %w", err)
		}
		return nil
	}

	if err := sleepCtx(ctx, calcWait(opts.InitialWait, e.attempt)); err != nil {
		return err
	}

	handlerErr := handler(e.payload)
	if handlerErr == nil {
		return nil
	}
	if err := Log(l, RawPayload(e.payload), handlerErr, e.attempt+1); err != nil {
		return fmt.Errorf("write failed item back to retry log: %w", err)
	}
	return nil
}

// entry is one parsed retry-log line.
type entry struct {
	attempt   int
	payload   []byte // aliases the caller's payload buffer
	exhausted bool   // attempt has reached ReplayOptions.MaxAttempts
	reason    string // set only when exhausted
}

func (l *Logger) parseEntry(raw []byte, maxAttempts int, payloadBuf *[]byte) (entry, bool) {
	parser := l.parserPool.Get()
	defer l.parserPool.Put(parser)

	v, err := parser.ParseBytes(raw)
	if err != nil {
		return entry{}, false
	}
	payload := v.Get("payload")
	if payload == nil {
		return entry{}, false
	}

	*payloadBuf = payload.MarshalTo((*payloadBuf)[:0])
	e := entry{attempt: v.GetInt("attempt"), payload: *payloadBuf}
	if maxAttempts > 0 && e.attempt >= maxAttempts {
		e.exhausted = true
		// Copy now: the parser's memory is reused once it is returned to the pool.
		e.reason = string(v.GetStringBytes("reason"))
	}
	return e, true
}

// quarantine copies a line that is not a valid entry to the permanent-failure
// log as a JSON string, so it is kept for inspection instead of dropped.
func (l *Logger) quarantine(raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil // blank line: nothing to keep
	}
	if err := LogPermanent(l, string(raw), "dletter: unparseable retry-log line"); err != nil {
		return fmt.Errorf("move unparseable line to permanent log: %w", err)
	}
	return nil
}

// sleepCtx waits for d, or returns ctx.Err() if ctx is done first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// removeReplayed deletes a fully replayed backup, then its checkpoint. The
// backup goes first: if deleting it fails, the checkpoint still marks every
// line as handled, so the next Replay skips them and only retries the delete.
func removeReplayed(backupPath, checkpointPath string) error {
	if err := removeIfExists(backupPath); err != nil {
		return fmt.Errorf("dletter: remove replayed backup: %w", err)
	}
	if err := removeIfExists(checkpointPath); err != nil {
		return fmt.Errorf("dletter: remove checkpoint: %w", err)
	}
	return nil
}

// removeIfExists deletes path. A file that is already gone (for example a
// plain backup that lumberjack compressed in the meantime) is not an error.
func removeIfExists(path string) error {
	err := os.Remove(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func calcWait(initial time.Duration, attempt int) time.Duration {
	const maxWait = 30 * time.Second

	wait := initial * time.Duration(1<<uint(attempt))
	if wait > maxWait {
		wait = maxWait
	}

	jitterBase := int64(wait / 10)
	if jitterBase > 0 {
		wait += time.Duration(rand.Int64N(jitterBase))
	}
	return wait
}

func (l *Logger) backupFiles() ([]string, error) {
	dir := filepath.Dir(l.filename)
	base := filepath.Base(l.filename)
	ext := filepath.Ext(base)
	prefix := base[:len(base)-len(ext)]

	pattern := filepath.Join(dir, prefix+"-*"+ext)
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, err
	}

	gzPattern := filepath.Join(dir, prefix+"-*"+ext+".gz")
	gzMatches, err := filepath.Glob(gzPattern)
	if err != nil {
		return nil, err
	}

	all := append(matches, gzMatches...)
	return sortByMtime(all)
}

func sortByMtime(paths []string) ([]string, error) {
	type entry struct {
		path  string
		mtime time.Time
	}
	entries := make([]entry, 0, len(paths))
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("stat %s: %w", p, err)
		}
		entries = append(entries, entry{p, info.ModTime()})
	}
	slices.SortFunc(entries, func(a, b entry) int {
		return a.mtime.Compare(b.mtime)
	})
	sorted := make([]string, len(entries))
	for i, e := range entries {
		sorted[i] = e.path
	}
	return sorted, nil
}

func openBackup(path string) (io.ReadCloser, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}

	if filepath.Ext(path) == ".gz" {
		gz, err := gzip.NewReader(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		return &gzReadCloser{gz: gz, f: f}, nil
	}

	return f, nil
}

// checkpoint records how many lines of one backup file have been handled.
// It is stored next to the backup as "<backup>-state": 16 bytes holding the
// line count and a check value, so a torn or corrupt file is detected and
// replay restarts from the first line (at-least-once, never skipping).
type checkpoint struct {
	f    *os.File
	path string
	next int64 // index of the first line not yet handled
	sync bool  // fsync after every save
}

const (
	checkpointSize  = 16
	checkpointCheck = 0xDEADBEEFCAFEBABE
)

func openCheckpoint(backupPath string, sync bool) (*checkpoint, error) {
	path := backupPath + "-state"
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0644)
	if err != nil {
		return nil, fmt.Errorf("dletter: open checkpoint: %w", err)
	}

	buf := make([]byte, checkpointSize)
	_, err = io.ReadFull(f, buf)
	switch {
	case err == nil:
		next, _ := decodeCheckpoint(buf) // corrupt: start from line 0
		return &checkpoint{f: f, path: path, next: next, sync: sync}, nil
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return &checkpoint{f: f, path: path, sync: sync}, nil // new or short file
	default:
		_ = f.Close() // the read error is the one to report
		return nil, fmt.Errorf("dletter: read checkpoint: %w", err)
	}
}

// save records that lines before next have been handled.
func (c *checkpoint) save(next int64) error {
	if _, err := c.f.WriteAt(encodeCheckpoint(next), 0); err != nil {
		return err
	}
	if c.sync {
		if err := c.f.Sync(); err != nil {
			return fmt.Errorf("fsync: %w", err)
		}
	}
	c.next = next
	return nil
}

func (c *checkpoint) close() error {
	return c.f.Close()
}

func encodeCheckpoint(next int64) []byte {
	buf := make([]byte, checkpointSize)
	binary.LittleEndian.PutUint64(buf[0:8], uint64(next))
	binary.LittleEndian.PutUint64(buf[8:16], uint64(next)^checkpointCheck)
	return buf
}

// decodeCheckpoint returns the stored line count, or 0 and false if buf is
// not a valid checkpoint.
func decodeCheckpoint(buf []byte) (int64, bool) {
	if len(buf) != checkpointSize {
		return 0, false
	}
	next := binary.LittleEndian.Uint64(buf[0:8])
	check := binary.LittleEndian.Uint64(buf[8:16])
	if check != next^checkpointCheck {
		return 0, false
	}
	return int64(next), true
}

// need a wrapper to close both gz reader and underlying file
type gzReadCloser struct {
	gz *gzip.Reader
	f  *os.File
}

func (g *gzReadCloser) Read(p []byte) (n int, err error) { return g.gz.Read(p) }
func (g *gzReadCloser) Close() error {
	return errors.Join(g.gz.Close(), g.f.Close())
}
