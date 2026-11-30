//go:build linux

package ioobserve

import "golang.org/x/sys/unix"

// statfs는 path가 속한 파일시스템의 전체·가용 바이트(f_blocks·f_bavail × f_bsize)다.
func statfs(path string) (uint64, uint64, error) {
	var s unix.Statfs_t
	if err := unix.Statfs(path, &s); err != nil {
		return 0, 0, err
	}
	return s.Blocks * uint64(s.Bsize), s.Bavail * uint64(s.Bsize), nil
}
