package proc

import (
	"context"
	"os"
	"testing"
)

func TestDarwinListingIsBoundedAndSaysSo(t *testing.T) {
	l, err := darwin{max: 1}.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Processes) != 1 || !l.Truncated {
		t.Errorf("max 1: %d processes, truncated=%v", len(l.Processes), l.Truncated)
	}
}

func TestDarwinNeverReportsAProcessWithoutAnExecutable(t *testing.T) {
	l, err := System().List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range l.Processes {
		if p.Exe == "" || p.PID <= 0 || p.Start.IsZero() {
			t.Fatalf("incomplete process %+v", p)
		}
	}
	// pid 0 (the kernel) and other users' processes cannot be read by an
	// ordinary user; they are COUNTED, not silently dropped.
	if os.Geteuid() != 0 && l.Unreadable == 0 {
		t.Error("an unprivileged listing reported nothing unreadable")
	}
}
