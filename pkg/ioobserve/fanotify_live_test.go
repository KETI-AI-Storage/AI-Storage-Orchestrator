//go:build linux

package ioobserve

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestWatchMountLive는 root 권한에서 실제 마운트에 mark를 걸어 이벤트 수집을 확인한다(KETI_FANOTIFY_LIVE=1일 때만).
func TestWatchMountLive(t *testing.T) {
	dir := os.Getenv("KETI_FANOTIFY_LIVE")
	if dir == "" {
		t.Skip("set KETI_FANOTIFY_LIVE=<dir on a dedicated mount>")
	}
	w, err := WatchMount(dir, 10)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "keti-live.txt")
	_ = os.WriteFile(p, []byte("x"), 0o644)
	_, _ = os.ReadFile(p)
	_, _ = os.ReadDir(dir)
	time.Sleep(700 * time.Millisecond)
	w.Close()
	_ = os.Remove(p)
	c := w.Counter.Counts()
	if c["modify"] == 0 || c["readdir"] == 0 {
		t.Fatalf("counts = %v recent=%v", c, w.Counter.Recent())
	}
	t.Logf("counts=%v recent=%v", c, w.Counter.Recent())
}
