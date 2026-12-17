package dletter

import (
	"path/filepath"
	"testing"

	"gopkg.in/natefinch/lumberjack.v2"
)

func TestOptions(t *testing.T) {
	tmpFile := filepath.Join(t.TempDir(), "test_opts.log")
	l, err := New(tmpFile, WithMaxSize(10), WithMaxBackups(2), WithMaxAge(7), WithCompress(false), WithSyncWrites(true))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	lj, ok := l.retryWriter.(*lumberjack.Logger)
	if !ok {
		t.Fatalf("expected writer to be *lumberjack.Logger")
	}
	if lj.MaxSize != 10 || lj.MaxBackups != 2 || lj.MaxAge != 7 || lj.Compress != false {
		t.Errorf("options not applied correctly: %+v", lj)
	}
	if !l.syncWrites {
		t.Error("WithSyncWrites(true) not applied")
	}
}

func TestOptions_Defaults(t *testing.T) {
	l, err := New(filepath.Join(t.TempDir(), "test_defaults.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	lj, ok := l.retryWriter.(*lumberjack.Logger)
	if !ok {
		t.Fatalf("expected writer to be *lumberjack.Logger")
	}
	if lj.MaxSize != 100 || lj.MaxBackups != 5 || lj.MaxAge != 14 || !lj.Compress {
		t.Errorf("unexpected defaults: %+v", lj)
	}
	if l.syncWrites {
		t.Error("sync writes must be off by default")
	}
}
