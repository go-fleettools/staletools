package proc

import "bytes"

// execPath extracts the executable path from a kern.procargs2 buffer: an
// int32 argc, then the NUL-terminated exec path, then padding, argv, env.
// It is platform-independent so it can be tested and fuzzed anywhere.
// ok is false for a buffer that does not hold one.
func execPath(buf []byte) (string, bool) {
	if len(buf) < 5 {
		return "", false
	}
	rest := buf[4:]
	i := bytes.IndexByte(rest, 0)
	if i <= 0 {
		return "", false
	}
	return string(rest[:i]), true
}
