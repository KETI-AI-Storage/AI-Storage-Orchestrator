//go:build linux

package ioobserve

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// MountWatcher는 마운트 하나(컨테이너의 PVC bind mount)에 fanotify mount mark를 건 관측기다.
// 같은 NFS superblock을 공유해도 mount mark는 마운트 단위로 분리된다(4.80 실측 확인).
type MountWatcher struct {
	fd      int
	Counter *EventCounter
	stop    chan struct{}
	done    chan struct{}
}

// WatchMount는 path(예: /proc/<pid>/root/<mount_path>)가 속한 마운트를 관측한다. CAP_SYS_ADMIN 필요.
func WatchMount(path string, maxRecent int) (*MountWatcher, error) {
	fd, err := unix.FanotifyInit(unix.FAN_CLASS_NOTIF|unix.FAN_CLOEXEC|unix.FAN_NONBLOCK, unix.O_RDONLY|unix.O_LARGEFILE)
	if err != nil {
		return nil, fmt.Errorf("fanotify_init: %w", err)
	}
	if err := unix.FanotifyMark(fd, unix.FAN_MARK_ADD|unix.FAN_MARK_MOUNT, FanotifyMask, unix.AT_FDCWD, path); err != nil {
		unix.Close(fd)
		return nil, fmt.Errorf("fanotify_mark %s: %w", path, err)
	}
	w := &MountWatcher{fd: fd, Counter: NewEventCounter(maxRecent), stop: make(chan struct{}), done: make(chan struct{})}
	go w.loop()
	return w, nil
}

func (w *MountWatcher) loop() {
	defer close(w.done)
	defer unix.Close(w.fd)
	buf := make([]byte, 64*1024)
	for {
		select {
		case <-w.stop:
			return
		default:
		}
		pfd := []unix.PollFd{{Fd: int32(w.fd), Events: unix.POLLIN}}
		if _, err := unix.Poll(pfd, 500); err != nil && err != unix.EINTR {
			return
		}
		n, err := unix.Read(w.fd, buf)
		if err != nil {
			if err == unix.EINTR || err == unix.EAGAIN {
				continue
			}
			return
		}
		evs, _ := DecodeFanotify(buf[:n])
		now := time.Now()
		for _, e := range evs {
			name, isDir := "", false
			if e.FD >= 0 {
				name, _ = os.Readlink("/proc/self/fd/" + strconv.Itoa(int(e.FD)))
				var st unix.Stat_t
				if unix.Fstat(int(e.FD), &st) == nil {
					isDir = st.Mode&unix.S_IFMT == unix.S_IFDIR
				}
				unix.Close(int(e.FD))
			}
			w.Counter.Record(e.Mask, isDir, name, now)
		}
	}
}

// Close는 관측을 멈추고 루프 종료를 기다린다.
func (w *MountWatcher) Close() {
	close(w.stop)
	<-w.done
}
