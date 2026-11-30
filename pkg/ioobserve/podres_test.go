package ioobserve

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindPodCgroupSystemdAndCgroupfs(t *testing.T) {
	root := t.TempDir()
	uid := "0884bbf0-f50b-4743-b158-462d5a5d923c"
	pod := filepath.Join(root, "kubepods.slice", "kubepods-burstable.slice", "kubepods-burstable-pod0884bbf0_f50b_4743_b158_462d5a5d923c.slice")
	for _, c := range []string{"cri-containerd-aaa.scope", "cri-containerd-bbb.scope"} {
		_ = os.MkdirAll(filepath.Join(pod, c), 0o755)
		_ = os.WriteFile(filepath.Join(pod, c, "cgroup.procs"), []byte("11\n12\n"), 0o644)
	}
	_ = os.WriteFile(filepath.Join(pod, "cri-containerd-bbb.scope", "cgroup.procs"), []byte("13\n"), 0o644)
	pc, err := FindPodCgroup(root, uid)
	if err != nil {
		t.Fatal(err)
	}
	if pc.Dir != pod || len(pc.Containers) != 2 || len(pc.IDs) != 3 {
		t.Fatalf("pod cgroup = %+v", pc)
	}
	pids := pc.PIDs()
	if len(pids) != 3 {
		t.Fatalf("pids = %v", pids)
	}
	// cgroupfs 드라이버 경로
	root2 := t.TempDir()
	pod2 := filepath.Join(root2, "kubepods", "besteffort", "pod"+uid)
	_ = os.MkdirAll(filepath.Join(pod2, "c1"), 0o755)
	if pc2, err := FindPodCgroup(root2, uid); err != nil || pc2.Dir != pod2 {
		t.Fatalf("cgroupfs = %+v %v", pc2, err)
	}
	if _, err := FindPodCgroup(root2, "nope"); err == nil {
		t.Fatal("missing pod must error")
	}
}

const mountInfo = `33 1 8:2 / / rw,relatime shared:1 - ext4 /dev/sda2 rw
1201 1190 0:52 /kubeflow-user-example-com-ai-storage-tier-nvme-pvc-7c49 /tier-nvme rw,relatime - nfs4 10.0.4.80:/mnt/nfs-volume/kubeflow-user-example-com-ai-storage-tier-nvme-pvc-7c49 rw,vers=4.2
1202 1190 0:52 /x /data\040dir rw - nfs4 10.0.4.80:/mnt/nfs-volume/x rw
`

func TestParseMountInfo(t *testing.T) {
	ms := ParseMountInfo(mountInfo)
	if len(ms) != 3 {
		t.Fatalf("mounts = %+v", ms)
	}
	m, ok := MountByPath(ms, "/tier-nvme")
	if !ok || m.ID != 1201 || m.FSType != "nfs4" || m.Source != "10.0.4.80:/mnt/nfs-volume/kubeflow-user-example-com-ai-storage-tier-nvme-pvc-7c49" {
		t.Fatalf("mount = %+v", m)
	}
	if m2, ok := MountByPath(ms, "/data dir"); !ok || m2.ID != 1202 {
		t.Fatalf("octal-escaped path = %+v", m2)
	}
}
