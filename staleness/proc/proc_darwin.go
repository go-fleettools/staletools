package proc

import (
	"context"
	"time"

	"golang.org/x/sys/unix"
)

// System lists processes through sysctl kern.proc.all and kern.procargs2,
// without cgo. Read-only.
func System() Lister {
	return darwin{
		max:   MaxProcesses,
		kinfo: func() ([]unix.KinfoProc, error) { return unix.SysctlKinfoProcSlice("kern.proc.all") },
		args:  func(pid int) ([]byte, error) { return unix.SysctlRaw("kern.procargs2", pid) },
	}
}

// darwin carries its two system calls so a test can drive the logic around
// them: the pid filter, the bound, the unreadable count.
type darwin struct {
	max   int
	kinfo func() ([]unix.KinfoProc, error)
	args  func(pid int) ([]byte, error)
}

func (d darwin) List(ctx context.Context) (Listing, error) {
	kps, err := d.kinfo()
	if err != nil {
		return Listing{}, err
	}
	var l Listing
	for _, kp := range kps {
		if err := ctx.Err(); err != nil {
			return l, err
		}
		pid := int(kp.Proc.P_pid)
		if pid <= 0 {
			continue
		}
		if len(l.Processes) >= d.max {
			l.Truncated = true
			break
		}
		buf, err := d.args(pid)
		exe, ok := execPath(buf)
		if err != nil || !ok {
			l.Unreadable++
			continue
		}
		st := kp.Proc.P_starttime
		l.Processes = append(l.Processes, Process{
			PID: pid, Exe: exe,
			Start: time.Unix(int64(st.Sec), int64(st.Usec)*1000),
		})
	}
	return l, nil
}
