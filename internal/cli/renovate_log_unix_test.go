//go:build unix

package cli

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

func TestRenovateLogRejectsHardLinks(t *testing.T) {
	t.Parallel()

	path, before := existingRenovateLog(t)

	// A second name keeps the inode. The link count on the descriptor,
	// unlike the one from Lstat, must catch this change before chmod.
	alias := path + ".link"
	if err := os.Link(path, alias); err != nil {
		t.Fatal(err)
	}

	if err := tryOpenRenovateLog(path, before); !errors.Is(err, errRenovateLog) {
		t.Errorf("append after link creation returned %v", err)
	}

	if err := resetRenovateLog(alias); !errors.Is(err, errRenovateLog) {
		t.Errorf("reset via hard link returned %v", err)
	}

	if contents, err := os.ReadFile(path); err != nil || string(contents) != "original" {
		t.Errorf("original contents = %q, err = %v", contents, err)
	}

	if info, err := os.Stat(path); err != nil || info.Mode() != before.Mode() {
		t.Errorf("original permissions changed: %v, %v", info, err)
	}
}

func TestRenovateLogReplacedByFIFO(t *testing.T) {
	t.Parallel()

	path, before := existingRenovateLog(t)
	if err := os.Rename(path, path+".old"); err != nil {
		t.Fatal(err)
	}

	if err := exec.CommandContext(t.Context(), "mkfifo", path).Run(); err != nil {
		t.Fatal(err)
	}

	// A writer must fail without waiting for a reader. Open a reader on
	// timeout too, so a regression doesn't strand a blocked writer.
	done := make(chan error, 1)

	go func() { done <- tryOpenRenovateLog(path, before) }()

	var blocked bool

	select {
	case err := <-done:
		if !errors.Is(err, syscall.ENXIO) {
			t.Errorf("FIFO without a reader returned %v", err)
		}
	case <-time.After(5 * time.Second):
		blocked = true
	}

	reader, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = reader.Close() }()

	if blocked {
		select {
		case err := <-done:
			t.Fatalf("opening the log waited for a FIFO reader, then returned %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("opening the log still blocked with a FIFO reader")
		}
	}

	// With a reader, OpenFile succeeds and the handle check must reject it.
	if err := tryOpenRenovateLog(path, before); !errors.Is(err, errRenovateLog) {
		t.Errorf("FIFO with a reader returned %v", err)
	}
}
