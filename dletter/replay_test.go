package dletter

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/natefinch/lumberjack.v2"
)

func BenchmarkReplay(b *testing.B) {
	tmpFile := filepath.Join(b.TempDir(), "test_replay_bench.log")
	l, err := New(tmpFile)
	if err != nil {
		b.Fatal(err)
	}
	defer l.Close()

	payload := ReservationDeadletter{
		Type: "reservation_fail",
		Qty:  10,
	}
	benchErr := errors.New("timeout error occurred")

	for i := 0; i < 1000; i++ {
		_ = Log(l, payload, benchErr, 0)
	}

	opts := ReplayOptions{
		MaxAttempts: 1,
		InitialWait: 0,
	}
	ctx := context.Background()
	handler := func(payload []byte) error { return nil }

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		_ = l.Replay(ctx, handler, opts)
	}
}

func TestReplay(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test_replay.log")
	permFile := filepath.Join(tmpDir, "permanent-"+"test_replay.log")
	l, err := New(tmpFile)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	Log(l, ReservationDeadletter{Type: "id_1", Qty: 10}, errors.New("err1"), 0)
	Log(l, ReservationDeadletter{Type: "id_fail", Qty: 10}, errors.New("err2"), 0)
	Log(l, ReservationDeadletter{Type: "id_fail_max", Qty: 10}, errors.New("err3"), 3)
	Log(l, ReservationDeadletter{Type: "id_4", Qty: 10}, errors.New("err4"), 0)
	Log(l, ReservationDeadletter{Type: "id_5", Qty: 10}, errors.New("err5"), 0)

	var count int32
	handler := func(payload []byte) error {
		atomic.AddInt32(&count, 1)
		str := string(payload)
		if strings.Contains(str, "fail") {
			return errors.New("fail again")
		}
		return nil
	}

	opts := ReplayOptions{
		MaxAttempts: 3,
		InitialWait: time.Millisecond * 2,
	}

	ctx := context.Background()
	err = l.Replay(ctx, handler, opts)
	if err != nil {
		t.Fatal(err)
	}

	if atomic.LoadInt32(&count) != 4 {
		t.Errorf("expected replay handler to be called 4 times, got %d", count)
	}

	content, err := os.ReadFile(tmpFile)
	if err != nil {
		t.Fatal(err)
	}

	lines := strings.Split(strings.TrimSpace(string(content)), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 lines in file, got %d from content: %q", len(lines), string(content))
	}
	if !strings.Contains(lines[0], "fail") {
		t.Fatalf("expected last line  contain fail, got %q", lines[0])
	}

	permContent, err := os.ReadFile(permFile)
	if err != nil {
		t.Fatal(err)
	}
	permLines := strings.Split(strings.TrimSpace(string(permContent)), "\n")
	if len(permLines) != 1 {
		t.Fatalf("expected 1 lines in file, got %d from content: %q", len(permLines), string(permContent))
	}
	if !strings.Contains(permLines[0], "fail") {
		t.Fatalf("expected last line  contain fail, got %q", permLines[0])
	}
}

func TestReplayContextCancel(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "test_replay_cancel.log")
	l, _ := New(tmpFile)
	defer l.Close()

	Log(l, ReservationDeadletter{Type: "id_1", Qty: 10}, errors.New("err1"), 0)
	Log(l, ReservationDeadletter{Type: "id_2", Qty: 10}, errors.New("err2"), 0)

	ctx, cancel := context.WithCancel(context.Background())
	var count int32
	handler := func(payload []byte) error {
		atomic.AddInt32(&count, 1)
		cancel()
		return nil
	}

	err := l.Replay(ctx, handler, ReplayOptions{InitialWait: 0})
	if err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}
	if atomic.LoadInt32(&count) != 1 {
		t.Errorf("expected 1 execution before cancel, got %d", count)
	}
}

func TestCalcWait(t *testing.T) {
	// Zero initial always produces zero wait regardless of attempt.
	for attempt := 0; attempt < 10; attempt++ {
		if w := calcWait(0, attempt); w != 0 {
			t.Errorf("attempt %d: expected 0 with zero initial, got %v", attempt, w)
		}
	}

	// Wait must never exceed 30s cap + 10% jitter (33s total).
	const hardCap = 33 * time.Second
	for attempt := 0; attempt < 40; attempt++ {
		if w := calcWait(time.Hour, attempt); w > hardCap {
			t.Errorf("attempt %d: wait %v exceeds hard cap %v", attempt, w, hardCap)
		}
	}

	// With tiny initial (1ns), jitter base rounds to 0 → deterministic doubling.
	prev := time.Duration(0)
	for attempt := 0; attempt < 6; attempt++ {
		w := calcWait(time.Nanosecond, attempt)
		if w < prev {
			t.Errorf("wait decreased at attempt %d: %v < %v", attempt, w, prev)
		}
		prev = w
	}
}

func TestReplay_StateFileResume(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "test_resume.log")
	// Compress=false prevents async lumberjack rename racing with our state file.
	l, err := New(tmpFile, WithCompress(false), WithMaxAge(0), WithMaxBackups(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	const total = 5
	for i := 0; i < total; i++ {
		Log(l, ReservationDeadletter{Type: fmt.Sprintf("id_%d", i), Qty: i}, errors.New("err"), 0)
	}

	// Rotate now so we know the backup file path before calling Replay.
	// Sleep >1ms so that Replay's internal Rotate() gets a different lumberjack
	// timestamp — otherwise both backups collide on the same millisecond filename
	// and os.Rename silently overwrites the first backup with the empty second one.
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	backups, err := l.backupFiles()
	if err != nil || len(backups) != 1 {
		t.Fatalf("expected 1 backup, got %d: %v", len(backups), err)
	}
	backupPath := backups[0]

	// Simulate a crash after 3 items by writing the checkpoint file directly,
	// in the same format the real code uses.
	if err := os.WriteFile(backupPath+"-state", encodeCheckpoint(3), 0644); err != nil {
		t.Fatal(err)
	}

	// Single Replay: must skip lines 0-2 and process only lines 3 and 4.
	var count int32
	if err := l.Replay(context.Background(), func(payload []byte) error {
		atomic.AddInt32(&count, 1)
		return nil
	}, ReplayOptions{}); err != nil {
		t.Fatal(err)
	}

	if got := atomic.LoadInt32(&count); got != total-3 {
		t.Errorf("expected %d items after resume from line 3, got %d", total-3, got)
	}
}

func TestReplay_GzipBackup(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test_gz.log")
	// Disable cleanup so lumberjack doesn't remove the manually created .gz backup.
	l, err := New(tmpFile, WithMaxAge(0), WithMaxBackups(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	// Write a valid .gz backup manually — must match the filename pattern.
	gzPath := filepath.Join(tmpDir, "test_gz-2020-01-01T00-00-00.000.log.gz")
	func() {
		f, err := os.Create(gzPath)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		gz := gzip.NewWriter(f)
		defer gz.Close()
		for i := 0; i < 3; i++ {
			line := fmt.Sprintf(`{"ts":1,"attempt":0,"reason":"test","payload":{"type":"gz_%d","qty":1}}`+"\n", i)
			gz.Write([]byte(line)) //nolint:errcheck
		}
	}()

	var count int32
	handler := func(payload []byte) error {
		atomic.AddInt32(&count, 1)
		return nil
	}
	if err := l.Replay(context.Background(), handler, ReplayOptions{MaxAttempts: 1}); err != nil {
		t.Fatal(err)
	}
	if got := atomic.LoadInt32(&count); got != 3 {
		t.Errorf("expected 3 items from gz backup, got %d", got)
	}
}

func TestReplay_BackupMtimeOrder(t *testing.T) {
	tmpDir := t.TempDir()
	tmpFile := filepath.Join(tmpDir, "test_order.log")
	// Disable age/count cleanup so lumberjack doesn't remove the manually created backups.
	l, err := New(tmpFile, WithCompress(false), WithMaxAge(0), WithMaxBackups(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	writeBackup := func(path, typ string) {
		t.Helper()
		line := fmt.Sprintf(`{"ts":1,"attempt":0,"reason":"test","payload":{"type":%q,"qty":1}}`+"\n", typ)
		if err := os.WriteFile(path, []byte(line), 0644); err != nil {
			t.Fatal(err)
		}
	}

	fileA := filepath.Join(tmpDir, "test_order-2020-01-01T00-00-01.000.log")
	fileB := filepath.Join(tmpDir, "test_order-2020-01-01T00-00-02.000.log")
	writeBackup(fileA, "first")
	writeBackup(fileB, "second")

	now := time.Now()
	os.Chtimes(fileA, now.Add(-2*time.Hour), now.Add(-2*time.Hour)) //nolint:errcheck
	os.Chtimes(fileB, now.Add(-1*time.Hour), now.Add(-1*time.Hour)) //nolint:errcheck

	var order []string
	handler := func(payload []byte) error {
		var v struct {
			Type string `json:"type"`
		}
		json.Unmarshal(payload, &v) //nolint:errcheck
		order = append(order, v.Type)
		return nil
	}

	if err := l.Replay(context.Background(), handler, ReplayOptions{}); err != nil {
		t.Fatal(err)
	}

	if len(order) != 2 {
		t.Fatalf("expected 2 items, got %d: %v", len(order), order)
	}
	if order[0] != "first" || order[1] != "second" {
		t.Errorf("wrong replay order: got %v, want [first second]", order)
	}
}

func TestReplay_WriteFailureKeepsCheckpoint(t *testing.T) {
	tests := []struct {
		name        string
		lines       []string
		maxAttempts int
		failLog     string   // "retry" or "permanent": rejects writes during the first Replay
		failIDs     []string // the handler fails for these IDs

		wantCheckpoint int64    // lines handled when the first Replay stops
		wantFirst      []string // handler deliveries, first Replay
		wantSecond     []string // handler deliveries, second Replay
		wantRetry      int      // lines in the retry log after the second Replay
		wantPermanent  int      // lines in the permanent log after the second Replay
	}{
		{
			name:           "writing a failed item back to the retry log fails",
			lines:          []string{entryLine("p-1", 0), entryLine("p-2", 0), entryLine("p-3", 0)},
			failLog:        "retry",
			failIDs:        []string{"p-2"},
			wantCheckpoint: 1,
			wantFirst:      []string{"p-1", "p-2"},
			wantSecond:     []string{"p-2", "p-3"},
			wantRetry:      1,
		},
		{
			name:           "moving an exhausted item to the permanent log fails",
			lines:          []string{entryLine("p-1", 0), entryLine("p-2", 3), entryLine("p-3", 0)},
			maxAttempts:    3,
			failLog:        "permanent",
			wantCheckpoint: 1,
			wantFirst:      []string{"p-1"},
			wantSecond:     []string{"p-3"},
			wantPermanent:  1,
		},
		{
			name:           "checkpoint counts unparseable and exhausted lines",
			lines:          []string{entryLine("p-1", 0), "not json", entryLine("p-2", 3), entryLine("p-3", 0)},
			maxAttempts:    3,
			failLog:        "retry",
			failIDs:        []string{"p-3"},
			wantCheckpoint: 3,
			wantFirst:      []string{"p-1", "p-3"},
			wantSecond:     []string{"p-3"},
			wantRetry:      1,
			wantPermanent:  2, // "not json" and p-2, each written once
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			logPath := filepath.Join(dir, "orders.log")
			l, err := New(logPath, WithCompress(false), WithMaxAge(0), WithMaxBackups(0))
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()

			backup := filepath.Join(dir, "orders-2020-01-01T00-00-00.000.log")
			writeLines(t, backup, tt.lines)

			target := &l.retryWriter
			if tt.failLog == "permanent" {
				target = &l.deadWriter
			}
			fw := injectFaults(t, target)
			opts := ReplayOptions{MaxAttempts: tt.maxAttempts}
			ctx := context.Background()

			fw.fail.Store(true)
			var first []string
			err = l.Replay(ctx, recordingHandler(t, &first, tt.failIDs...), opts)
			if !errors.Is(err, errInjected) {
				t.Fatalf("first Replay error = %v, want %v", err, errInjected)
			}
			if got := readCheckpoint(t, backup); got != tt.wantCheckpoint {
				t.Errorf("checkpoint after failure = %d, want %d", got, tt.wantCheckpoint)
			}
			if !slices.Equal(first, tt.wantFirst) {
				t.Errorf("first Replay delivered %v, want %v", first, tt.wantFirst)
			}

			fw.fail.Store(false)
			var second []string
			if err := l.Replay(ctx, recordingHandler(t, &second, tt.failIDs...), opts); err != nil {
				t.Fatalf("second Replay: %v", err)
			}
			if !slices.Equal(second, tt.wantSecond) {
				t.Errorf("second Replay delivered %v, want %v", second, tt.wantSecond)
			}
			for _, p := range []string{backup, backup + "-state"} {
				if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
					t.Errorf("%s should be removed after a complete replay, stat error: %v", filepath.Base(p), err)
				}
			}
			if got := countLines(t, logPath); got != tt.wantRetry {
				t.Errorf("retry log has %d lines, want %d", got, tt.wantRetry)
			}
			if got := countLines(t, filepath.Join(dir, "permanent-orders.log")); got != tt.wantPermanent {
				t.Errorf("permanent log has %d lines, want %d", got, tt.wantPermanent)
			}
		})
	}
}

func TestReplay_PermanentLogKeepsReason(t *testing.T) {
	dir := t.TempDir()
	l, err := New(filepath.Join(dir, "orders.log"), WithCompress(false), WithMaxAge(0), WithMaxBackups(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	writeLines(t, filepath.Join(dir, "orders-2020-01-01T00-00-00.000.log"), []string{entryLine("p-1", 3)})
	if err := l.Replay(context.Background(), recordingHandler(t, new([]string)), ReplayOptions{MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}

	content, err := os.ReadFile(filepath.Join(dir, "permanent-orders.log"))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Reason  string          `json:"reason"`
		Payload json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(content, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", content, err)
	}
	if got.Reason != "seed" {
		t.Errorf("reason = %q, want %q (the original text, not JSON-quoted)", got.Reason, "seed")
	}
	if string(got.Payload) != `{"id":"p-1"}` {
		t.Errorf("payload = %s, want {\"id\":\"p-1\"}", got.Payload)
	}
}

func TestCheckpoint_SaveReportsWriteError(t *testing.T) {
	cp, err := openCheckpoint(filepath.Join(t.TempDir(), "orders-x.log"), false)
	if err != nil {
		t.Fatal(err)
	}
	if err := cp.close(); err != nil {
		t.Fatal(err)
	}
	if err := cp.save(1); err == nil {
		t.Fatal("save on an unwritable checkpoint returned nil, want an error")
	}
	if cp.next != 0 {
		t.Errorf("next = %d after a failed save, want 0", cp.next)
	}
}

func TestCheckpoint_Decode(t *testing.T) {
	corrupt := encodeCheckpoint(7)
	corrupt[0] ^= 0xFF

	tests := []struct {
		name   string
		buf    []byte
		want   int64
		wantOK bool
	}{
		{name: "valid", buf: encodeCheckpoint(42), want: 42, wantOK: true},
		{name: "zero", buf: encodeCheckpoint(0), want: 0, wantOK: true},
		{name: "corrupt check value", buf: corrupt, want: 0, wantOK: false},
		{name: "short", buf: encodeCheckpoint(7)[:8], want: 0, wantOK: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := decodeCheckpoint(tt.buf)
			if got != tt.want || ok != tt.wantOK {
				t.Errorf("decodeCheckpoint = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

// faultyWriter wraps a Logger's lumberjack writer and fails every Write while
// fail is set. Rotate and Close still reach lumberjack.
type faultyWriter struct {
	*lumberjack.Logger
	fail atomic.Bool
}

func (w *faultyWriter) Write(p []byte) (int, error) {
	if w.fail.Load() {
		return 0, errInjected
	}
	return w.Logger.Write(p)
}

// injectFaults replaces *w (a Logger's retry or dead writer) with a faultyWriter.
func injectFaults(t *testing.T, w *io.WriteCloser) *faultyWriter {
	t.Helper()
	lj, ok := (*w).(*lumberjack.Logger)
	if !ok {
		t.Fatalf("writer is %T, want *lumberjack.Logger", *w)
	}
	fw := &faultyWriter{Logger: lj}
	*w = fw
	return fw
}

// entryLine returns a retry-log line for a payload {"id": id}.
func entryLine(id string, attempt int) string {
	return fmt.Sprintf(`{"ts":1,"attempt":%d,"reason":"seed","payload":{"id":%q}}`, attempt, id)
}

func writeLines(t *testing.T, path string, lines []string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}

func readCheckpoint(t *testing.T, backupPath string) int64 {
	t.Helper()
	buf, err := os.ReadFile(backupPath + "-state")
	if err != nil {
		t.Fatal(err)
	}
	next, ok := decodeCheckpoint(buf)
	if !ok {
		t.Fatalf("checkpoint file %x is not valid", buf)
	}
	return next
}

// recordingHandler appends each delivered payload's id to delivered and
// fails for the ids in failIDs.
func recordingHandler(t *testing.T, delivered *[]string, failIDs ...string) Handler {
	return func(payload []byte) error {
		var p struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(payload, &p); err != nil {
			t.Errorf("unexpected payload %s: %v", payload, err)
			return err
		}
		*delivered = append(*delivered, p.ID)
		if slices.Contains(failIDs, p.ID) {
			return errors.New("downstream still failing")
		}
		return nil
	}
}

func TestRotate_BackToBackKeepsEveryBackup(t *testing.T) {
	dir := t.TempDir()
	l, err := New(filepath.Join(dir, "orders.log"), WithCompress(false), WithMaxAge(0), WithMaxBackups(0))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	if err := Log(l, PlainOrder{ID: "ord-1", Qty: 1}, errors.New("timeout"), 1); err != nil {
		t.Fatal(err)
	}
	// Without a guard, the second rotation usually lands in the same
	// millisecond and renames the empty active file over the first backup.
	for i := 0; i < 2; i++ {
		if err := l.Rotate(); err != nil {
			t.Fatal(err)
		}
	}

	backups, err := l.backupFiles()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 2 {
		t.Fatalf("got %d backups, want 2: %v", len(backups), backups)
	}
	total := 0
	for _, b := range backups {
		total += countLines(t, b)
	}
	if total != 1 {
		t.Errorf("backups hold %d lines, want the 1 logged line", total)
	}
}

func TestReplay_LineLongerThan64KiB(t *testing.T) {
	l, err := New(filepath.Join(t.TempDir(), "orders.log"), WithCompress(false))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	big := PlainOrder{ID: strings.Repeat("x", 200*1024), Qty: 1}
	if err := Log(l, big, errors.New("timeout"), 1); err != nil {
		t.Fatal(err)
	}

	var gotLen int
	err = l.Replay(context.Background(), func(payload []byte) error {
		var o PlainOrder
		if err := json.Unmarshal(payload, &o); err != nil {
			return err
		}
		gotLen = len(o.ID)
		return nil
	}, ReplayOptions{})
	if err != nil {
		t.Fatalf("Replay of a 200 KiB line: %v", err)
	}
	if gotLen != len(big.ID) {
		t.Errorf("handler got an id of %d bytes, want %d", gotLen, len(big.ID))
	}
}

func TestReplay_WithSyncWrites(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "orders.log")
	l, err := New(logPath, WithSyncWrites(true), WithCompress(false))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	var synced []string
	l.syncFile = func(path string) error {
		synced = append(synced, filepath.Base(path))
		return fsyncPath(path) // the real fsync, observed
	}

	for _, id := range []string{"p-1", "p-2"} {
		if err := Log(l, PlainOrder{ID: id, Qty: 1}, errors.New("timeout"), 1); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{"orders.log", "orders.log"}; !slices.Equal(synced, want) {
		t.Errorf("synced %v after two Log calls, want %v", synced, want)
	}

	synced = nil
	var delivered []string
	if err := l.Replay(context.Background(), recordingHandler(t, &delivered, "p-2"), ReplayOptions{}); err != nil {
		t.Fatalf("Replay with sync writes: %v", err)
	}
	if want := []string{"p-1", "p-2"}; !slices.Equal(delivered, want) {
		t.Errorf("delivered %v, want %v", delivered, want)
	}
	// p-2 failed again and was written back (and synced); the checkpoint
	// fsyncs go through its own file handle and are not observed here.
	if want := []string{"orders.log"}; !slices.Equal(synced, want) {
		t.Errorf("synced %v during Replay, want %v", synced, want)
	}
	if got := countLines(t, logPath); got != 1 {
		t.Errorf("retry log has %d lines, want 1", got)
	}
}
