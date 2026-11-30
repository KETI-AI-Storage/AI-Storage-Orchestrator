package ioobserve

import (
	"io/fs"
	"path/filepath"
)

// SizeBucketOrder는 file_count_by_size_bucket 버킷 키 순서다.
var SizeBucketOrder = []string{"lt_4k", "4k_64k", "64k_1m", "1m_64m", "ge_64m"}

// SmallFileThreshold는 소형 파일 기준(64KiB 미만)이다.
const SmallFileThreshold = 64 << 10

// SizeScan은 디렉터리 트리 스캔 결과다.
type SizeScan struct {
	Buckets    map[string]int64
	Files      int64
	TotalBytes int64
	Errors     int64
}

func bucketOf(size int64) string {
	switch {
	case size < 4<<10:
		return "lt_4k"
	case size < 64<<10:
		return "4k_64k"
	case size < 1<<20:
		return "64k_1m"
	case size < 64<<20:
		return "1m_64m"
	default:
		return "ge_64m"
	}
}

// ScanSizeBuckets는 root 아래 정규 파일을 크기 버킷별로 센다. 접근 불가 항목은 Errors로 센다.
func ScanSizeBuckets(root string) (SizeScan, error) {
	s := SizeScan{Buckets: map[string]int64{}}
	for _, k := range SizeBucketOrder {
		s.Buckets[k] = 0
	}
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			s.Errors++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			s.Errors++
			return nil
		}
		s.Buckets[bucketOf(info.Size())]++
		s.Files++
		s.TotalBytes += info.Size()
		return nil
	})
	return s, err
}

// SmallFileRatio는 64KiB 미만 파일 비율이다. 파일이 없으면 0이다(호출자가 Files로 판단).
func (s SizeScan) SmallFileRatio() float64 {
	if s.Files == 0 {
		return 0
	}
	return float64(s.Buckets["lt_4k"]+s.Buckets["4k_64k"]) / float64(s.Files)
}
