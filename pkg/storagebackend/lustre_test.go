package storagebackend

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const sampleDF = `UUID 1K-blocks Used Available Use% Mounted on
clstvol-OST0000_UUID 1000000 750000 250000 75% /mnt/lustre[OST:0]
clstvol-OST0001_UUID 2000000 1740000 260000 87% /mnt/lustre[OST:1]
filesystem_summary: 3000000 2490000 510000 83% /mnt/lustre
`

const samplePools = `Pools from clstvol:
clstvol.nvmepool
    OST0000
clstvol.coldpool
    OST0001
`

func TestParseLFSMapsPoolsToTiers(t *testing.T) {
	tiers, unmapped, err := ParseLFS(sampleDF, samplePools, "nvmepool", "coldpool")
	if err != nil {
		t.Fatal(err)
	}
	if len(unmapped) != 0 || len(tiers) != 2 {
		t.Fatalf("tiers=%d unmapped=%v", len(tiers), unmapped)
	}
	if tiers[0].Tier != "NVME" || *tiers[0].CapacityBytes != 1000000*1024 || *tiers[0].FreeBytes != 250000*1024 {
		t.Fatalf("nvme %+v free %d", tiers[0], *tiers[0].FreeBytes)
	}
	if tiers[1].Tier != "HDD" || *tiers[1].CapacityBytes != 2000000*1024 {
		t.Fatalf("hdd %+v", tiers[1])
	}
	if tiers[0].Quality.CapacityBytes != QualityMeasured || tiers[0].MaxIOPS != nil {
		t.Fatalf("iops must stay unset: %+v", tiers[0])
	}
}

func TestLustreFixtureDoesNotExec(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "df")
	pl := filepath.Join(dir, "pools")
	if err := os.WriteFile(df, []byte(sampleDF), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pl, []byte(samplePools), 0o644); err != nil {
		t.Fatal(err)
	}
	l := NewLustre(func(k string) string {
		switch k {
		case EnvLustreDFFile:
			return df
		case EnvLustrePoolFile:
			return pl
		default:
			return ""
		}
	})
	ns, err := l.QueryNodeStorage(context.Background(), "gpu-node1")
	if err != nil {
		t.Fatal(err)
	}
	if ns.Source != SourceBackend || len(ns.Tiers) != 2 || !ns.IsMeasured() {
		t.Fatalf("ns %+v", ns)
	}
}
