//go:build unix

package engine

import "syscall"

// RaiseFDLimit increases the RLIMIT_NOFILE soft limit up to target (clamped to
// the process hard limit) so macOS's default 256-FD limit does not cause EMFILE
// errors during multi-torrent swarms.
func RaiseFDLimit(target uint64) (uint64, error) {
	var rl syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return 0, err
	}
	if rl.Cur >= target {
		return rl.Cur, nil
	}
	desired := target
	if rl.Max > 0 && desired > rl.Max {
		desired = rl.Max
	}
	if desired <= rl.Cur {
		return rl.Cur, nil
	}
	rl.Cur = desired
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &rl); err != nil {
		return rl.Cur, err
	}
	return rl.Cur, nil
}
