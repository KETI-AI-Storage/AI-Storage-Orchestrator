package ioobserve

import (
	"os"
	"path/filepath"
	"testing"
)

func TestScanSizeBuckets(t *testing.T) {
	dir := t.TempDir()
	write := func(name string, size int) {
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a", 100)
	write("sub/b", 5000)
	write("sub/c", 70000)
	write("d", 2<<20)
	s, err := ScanSizeBuckets(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"lt_4k": 1, "4k_64k": 1, "64k_1m": 1, "1m_64m": 1, "ge_64m": 0}
	for k, v := range want {
		if s.Buckets[k] != v {
			t.Fatalf("bucket %s = %d (all=%v)", k, s.Buckets[k], s.Buckets)
		}
	}
	if s.Files != 4 || s.TotalBytes != int64(100+5000+70000+(2<<20)) {
		t.Fatalf("totals = %+v", s)
	}
	if r := s.SmallFileRatio(); r != 0.5 {
		t.Fatalf("small ratio = %v", r)
	}
}
