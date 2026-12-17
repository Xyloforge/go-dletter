package dletter

// This file shows the delivery guarantee Replay gives and the handler design
// it expects. Replay is at-least-once: a process that dies after the handler
// succeeded but before the checkpoint was saved delivers that item again
// after a restart. A handler that is idempotent (keyed on an ID stored in the
// payload) turns that into a business effect applied exactly once.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const (
	crashDirEnv   = "DLETTER_TEST_CRASH_DIR"
	crashExitCode = 42
)

// paymentEvent is a payload a payment service could park in the DLQ.
type paymentEvent struct {
	ID          string `json:"id"`
	AmountCents int64  `json:"amount_cents"`
}

// ledger stands in for the business store: one line per applied payment ID.
// A real service would use a table with a unique key on the payment ID; here
// a single append-mode write per payment plays that role.
type ledger struct{ path string }

func (lg ledger) applied() ([]string, error) {
	content, err := os.ReadFile(lg.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(content)), nil
}

func (lg ledger) apply(id string) error {
	f, err := os.OpenFile(lg.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(id + "\n")
	return errors.Join(writeErr, f.Close())
}

// idempotentHandler applies each payment to the ledger at most once, keyed
// by its ID. afterApply runs once the effect is stored; the crash test uses
// it to kill the process at the worst moment.
func idempotentHandler(lg ledger, afterApply func(id string)) Handler {
	return func(payload []byte) error {
		var ev paymentEvent
		if err := json.Unmarshal(payload, &ev); err != nil {
			return fmt.Errorf("decode payment: %w", err)
		}
		done, err := lg.applied()
		if err != nil {
			return err
		}
		if slices.Contains(done, ev.ID) {
			return nil // already applied: acknowledge without applying again
		}
		if err := lg.apply(ev.ID); err != nil {
			return err
		}
		afterApply(ev.ID)
		return nil
	}
}

// restartTestOptions turns compression off: lumberjack compresses rotated
// files in a background goroutine, and the crashing process could die in the
// middle of it, leaving a partial .gz behind.
func restartTestOptions() []Option {
	return []Option{WithCompress(false)}
}

func TestReplay_RestartBeforeCheckpoint(t *testing.T) {
	if dir := os.Getenv(crashDirEnv); dir != "" {
		replayThenCrash(dir) // child process: exits, never returns
		return
	}

	dir := t.TempDir()
	logPath := filepath.Join(dir, "payments.log")
	lg := ledger{path: filepath.Join(dir, "ledger")}

	// 1. Three payments failed downstream and were parked in the DLQ.
	l, err := New(logPath, restartTestOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"pay-1", "pay-2", "pay-3"} {
		if err := Log(l, paymentEvent{ID: id, AmountCents: 1000}, errors.New("gateway timeout"), 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. A separate replay process applies pay-1, then applies pay-2 and
	//    exits before Replay can save the checkpoint for pay-2.
	cmd := exec.Command(os.Args[0], "-test.run=^TestReplay_RestartBeforeCheckpoint$")
	cmd.Env = append(os.Environ(), crashDirEnv+"="+dir)
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != crashExitCode {
		t.Fatalf("replay process: got %v, want exit code %d; output:\n%s", err, crashExitCode, out)
	}
	assertLedger(t, lg, "pay-1", "pay-2")

	// 3. After the restart, Replay resumes from the checkpoint (after pay-1)
	//    and delivers pay-2 a second time: at-least-once.
	l2, err := New(logPath, restartTestOptions()...)
	if err != nil {
		t.Fatal(err)
	}
	defer l2.Close()

	var delivered []string
	record := recordingHandler(t, &delivered)
	apply := idempotentHandler(lg, func(string) {})
	err = l2.Replay(context.Background(), func(payload []byte) error {
		if err := record(payload); err != nil {
			return err
		}
		return apply(payload)
	}, ReplayOptions{})
	if err != nil {
		t.Fatalf("Replay after restart: %v", err)
	}
	if want := []string{"pay-2", "pay-3"}; !slices.Equal(delivered, want) {
		t.Errorf("delivered after restart %v, want %v", delivered, want)
	}

	// 4. Despite the second delivery, each payment was applied exactly once.
	assertLedger(t, lg, "pay-1", "pay-2", "pay-3")
}

// replayThenCrash runs in the child process started by
// TestReplay_RestartBeforeCheckpoint.
func replayThenCrash(dir string) {
	l, err := New(filepath.Join(dir, "payments.log"), restartTestOptions()...)
	if err != nil {
		fmt.Fprintln(os.Stderr, "New:", err)
		os.Exit(1)
	}
	lg := ledger{path: filepath.Join(dir, "ledger")}
	crashAfterPay2 := func(id string) {
		if id == "pay-2" {
			os.Exit(crashExitCode) // no deferred calls, no checkpoint save
		}
	}
	err = l.Replay(context.Background(), idempotentHandler(lg, crashAfterPay2), ReplayOptions{})
	fmt.Fprintln(os.Stderr, "Replay returned instead of crashing:", err)
	os.Exit(1)
}

func assertLedger(t *testing.T, lg ledger, want ...string) {
	t.Helper()
	got, err := lg.applied()
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("ledger = %v, want %v (each payment applied exactly once)", got, want)
	}
}
