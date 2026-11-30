package ioobserve

import "time"

// 공통 기능적 사유 문구(환경과 무관한 관측 수단의 성질). 환경별 사유는 profile.go(EnvProfile)로 주입한다.
const (
	ReasonNFSBlockNotCharged   = "NFS 클라이언트 경로로 파드 cgroup/blkio에 블록 I/O 미계상"
	ReasonNoStorageCache       = "스토리지 캐시 계층 부재, 페이지 캐시 범위만 관측"
	ReasonNoGetattrEvent       = "fanotify에 getattr 이벤트 없음, 볼륨들이 NFS superblock을 공유해 커널 카운터로 볼륨별 분리 불가"
	ReasonFanotifyLowerBound   = "커널이 미처리 동일 이벤트를 병합하므로 하한값"
	ReasonBlockNotAttributable = "블록 대기열·지연은 디바이스 단위로만 관측되어 파드 귀속 불가(node_metrics 참조)"
	ReasonNoReread             = "파일별 페이지캐시 재적재 추적 수단 없음으로 재읽기 폐기율 산출 불가"
	ReasonNoDecompression      = "워크로드의 압축 해제 입·출력 바이트를 구분하는 파일 유형별 I/O 추적 없음"
	ReasonRemoteNFSDevice      = "원격 NFS 서버의 블록 디바이스는 클라이언트 노드에서 관측 불가"
	ReasonCounterReset         = "구간 중 누적 카운터가 줄어듦(fanotify 감시 또는 노드 에이전트 재시작)으로 구간 값 산출 불가"
)

// MountCounters는 노드 에이전트가 관측한 마운트(볼륨) 하나의 누적 카운터다.
type MountCounters struct {
	Path         string           `json:"path"`
	MountID      uint64           `json:"mount_id"`
	FSType       string           `json:"fs_type"`
	Source       string           `json:"source"`
	ReadBytes    *uint64          `json:"read_bytes,omitempty"`  // VFS 요청 바이트(bpftrace, mnt_id 기준)
	WriteBytes   *uint64          `json:"write_bytes,omitempty"` // VFS 요청 바이트
	BytesReason  string           `json:"bytes_reason,omitempty"`
	Events       map[string]int64 `json:"events"` // fanotify 누적(하한)
	Recent       []IOEvent        `json:"recent,omitempty"`
	EventReason  string           `json:"event_reason,omitempty"`
	Device       string           `json:"device,omitempty"` // 볼륨을 담는 로컬 블록 디바이스(있을 때)
	DeviceReason string           `json:"device_reason,omitempty"`
}

// BlockDevice는 노드 블록 디바이스 누적 카운터와 지연 분포다.
type BlockDevice struct {
	Name       string    `json:"name"`
	DevT       uint64    `json:"dev_t"`
	Rotational bool      `json:"rotational"`
	Stat       BlockStat `json:"stat"`
	LatencyUS  Hist      `json:"latency_us"`
	HistReason string    `json:"hist_reason,omitempty"`
}

// AgentCounters는 노드 에이전트(GET /v1/pods/<uid>/counters)가 돌려주는 파드 누적 카운터다.
// 각 묶음은 사용 불가 시 *Reason에 기능적 원인을 담는다.
type AgentCounters struct {
	Node           string          `json:"node"`
	At             time.Time       `json:"at"`
	PodUID         string          `json:"pod_uid"`
	CgroupReason   string          `json:"cgroup_reason,omitempty"`
	IOStat         *CgroupIOStat   `json:"io_stat,omitempty"`
	PressureSomeUS *uint64         `json:"pressure_some_us,omitempty"`
	ProcIO         *ProcIO         `json:"proc_io,omitempty"`
	ProcReason     string          `json:"proc_reason,omitempty"`
	Net            *NetDev         `json:"net,omitempty"`
	NetReason      string          `json:"net_reason,omitempty"`
	BPF            *CgroupCounters `json:"bpf,omitempty"`
	BPFReason      string          `json:"bpf_reason,omitempty"`
	KFuncReason    string          `json:"kfunc_reason,omitempty"`
	Mounts         []MountCounters `json:"mounts,omitempty"`
	Devices        []BlockDevice   `json:"devices,omitempty"`
}

// VolumeSpec은 웹훅이 주입한 파드의 PVC 마운트 정보다(keti.apollo/volume-mounts).
type VolumeSpec struct {
	PVC       string `json:"pvc"`
	MountPath string `json:"mount_path"`
}

// VolumeScan은 사이드카가 볼륨 마운트에서 잰 파일 구성·용량이다.
type VolumeScan struct {
	MountPath              string
	Scan                   *SizeScan
	ScanReason             string
	TotalBytes, AvailBytes *uint64 // statvfs
	StatfsReason           string
}

// Observation은 한 시점의 관측이다(사이드카 자체 + 에이전트).
type Observation struct {
	At          time.Time
	ProcIO      *ProcIO // 사이드카가 공유 PID 네임스페이스에서 합산(자기 자신 제외)
	ProcReason  string
	Net         *NetDev
	NetReason   string
	Agent       *AgentCounters
	AgentReason string
	Scans       []VolumeScan
}
