package proc

import (
	"context"
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func kp(pid int32, sec int64) unix.KinfoProc {
	var k unix.KinfoProc
	k.Proc.P_pid = pid
	k.Proc.P_starttime.Sec = sec
	return k
}

func fakeDarwin(max int, kps []unix.KinfoProc, args map[int][]byte) darwin {
	return darwin{
		max:   max,
		kinfo: func() ([]unix.KinfoProc, error) { return kps, nil },
		args: func(pid int) ([]byte, error) {
			if b, ok := args[pid]; ok {
				return b, nil
			}
			return nil, errors.New("EPERM")
		},
	}
}

func argv(exe string) []byte { return append([]byte{1, 0, 0, 0}, append([]byte(exe), 0)...) }

func TestDarwinFilterBoundAndUnreadable(t *testing.T) {
	kps := []unix.KinfoProc{kp(0, 1), kp(-3, 1), kp(10, 100), kp(11, 200), kp(12, 300), kp(13, 400)}
	args := map[int][]byte{10: argv("/a"), 11: argv("/b"), 13: argv("/d"), 12: {1, 0, 0, 0}}
	l, err := fakeDarwin(10, kps, args).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// pids 0 and -3 are not processes; 12 has args with no path: unreadable.
	if len(l.Processes) != 3 || l.Unreadable != 1 || l.Truncated {
		t.Fatalf("%+v", l)
	}
	if p := l.Processes[1]; p.PID != 11 || p.Exe != "/b" || p.Start.Unix() != 200 {
		t.Errorf("%+v", p)
	}
	l, _ = fakeDarwin(10, []unix.KinfoProc{kp(10, 1), kp(11, 1)}, map[int][]byte{10: argv("/a")}).List(context.Background())
	if len(l.Processes) != 1 || l.Unreadable != 1 {
		t.Errorf("a failing args call must be counted, not listed: %+v", l)
	}
	l, _ = fakeDarwin(2, kps, args).List(context.Background())
	if len(l.Processes) != 2 || !l.Truncated {
		t.Errorf("max 2: %+v", l)
	}
}

func TestDarwinKinfoErrorIsAnError(t *testing.T) {
	d := darwin{max: 1, kinfo: func() ([]unix.KinfoProc, error) { return nil, errors.New("denied") }}
	if _, err := d.List(context.Background()); err == nil {
		t.Error("a failed process list was reported as an empty machine")
	}
}

func TestDarwinListingIsBoundedAndSaysSo(t *testing.T) {
	d := System().(darwin)
	d.max = 1
	l, err := d.List(context.Background())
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
	// Other users' processes cannot be read by an ordinary user; they are
	// COUNTED, not silently dropped.
	if os.Geteuid() != 0 && l.Unreadable == 0 {
		t.Error("an unprivileged listing reported nothing unreadable")
	}
}
