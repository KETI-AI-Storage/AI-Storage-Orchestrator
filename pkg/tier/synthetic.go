package tier

import (
	"context"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"encoding/json"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// EnvSyntheticNote는 synthetic provider 결과의 환경별 성능 해석 주의 문구(설치 환경 차트 values로 주입)다.
const EnvSyntheticNote = "TIER_SYNTHETIC_NOTE"

// defaultSyntheticNote는 환경 문구가 없을 때의 일반 주의 문구다(특정 환경을 단정하지 않음).
const defaultSyntheticNote = "synthetic provider: PV 라벨·StorageClass 파라미터 기반 모의 풀로 판정(실제 스토리지 풀 아님) — 이동은 라벨만 바뀌고 물리적 데이터 이동 없음, 티어 간 성능 차이 보장 안 됨"

// SyntheticNote는 synthetic provider 결과의 성능 해석 주의 문구다.
func SyntheticNote() string {
	if v := strings.TrimSpace(os.Getenv(EnvSyntheticNote)); v != "" {
		return v
	}
	return defaultSyntheticNote
}

// Synthetic은 4.80용 provider다. PVC→PV→(PV 라벨 또는 StorageClass 파라미터)→풀→티어로 판정하고,
// 쓰기는 PV 라벨(keti.apollo/*)을 바꾼다(물리 이동 없음, tier_source=synthetic).
type Synthetic struct {
	Client  kubernetes.Interface
	Mapping *Mapping
	History HistoryStore
}

// PVPath는 PV 백엔드 경로를 반환한다(nfs/hostPath/local/csi volumeAttributes).
func PVPath(pv *corev1.PersistentVolume) string {
	s := pv.Spec.PersistentVolumeSource
	switch {
	case s.NFS != nil:
		return s.NFS.Path
	case s.HostPath != nil:
		return s.HostPath.Path
	case s.Local != nil:
		return s.Local.Path
	case s.CSI != nil:
		for _, k := range []string{"path", "share", "subDir", "source"} {
			if v := s.CSI.VolumeAttributes[k]; v != "" {
				return v
			}
		}
	}
	return ""
}

// lookup은 PVC와 PV(바인딩 시)를 조회한다.
func lookup(ctx context.Context, c kubernetes.Interface, ns, name string) (*corev1.PersistentVolumeClaim, *corev1.PersistentVolume, error) {
	pvc, err := c.CoreV1().PersistentVolumeClaims(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, nil, fmt.Errorf("get pvc %s/%s: %w", ns, name, err)
	}
	if pvc.Spec.VolumeName == "" {
		return pvc, nil, nil
	}
	pv, err := c.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return pvc, nil, fmt.Errorf("get pv %s: %w", pvc.Spec.VolumeName, err)
	}
	return pvc, pv, nil
}

func scName(pvc *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) string {
	if pv != nil && pv.Spec.StorageClassName != "" {
		return pv.Spec.StorageClassName
	}
	if pvc.Spec.StorageClassName != nil {
		return *pvc.Spec.StorageClassName
	}
	return ""
}

// ResolvePVC는 PVC의 현재 티어를 판정한다.
func (s *Synthetic) ResolvePVC(ctx context.Context, ns, name string) (Reading, error) {
	r := Reading{Namespace: ns, PVC: name, Source: SourceSynthetic, Tier: Unknown}
	pvc, pv, err := lookup(ctx, s.Client, ns, name)
	if err != nil {
		return r, err
	}
	r.StorageClass = scName(pvc, pv)
	if pv == nil {
		r.Reason = "PVC가 아직 PV에 바인딩되지 않아 PV 기반 판정 불가"
		return r, nil
	}
	r.PV, r.Path = pv.Name, PVPath(pv)
	// 1) PV 라벨(synthetic이 동기화했거나 실증 provider가 기록한 값)
	if t := pv.Labels[LabelTier]; t != "" {
		r.Tier, r.Pool, r.Basis = Tier(t), pv.Labels[LabelPool], "pv-label"
		// 레거시 논리 계층(L1~S3)은 2티어 정규 값(NVME/HDD)으로 읽는다.
		r.LogicalTier = pv.Labels[LabelLogical]
		if n := s.Mapping.Normalize(r.LogicalTier); n != "" {
			r.LogicalTier = n
		}
		// v2.9가 unmapped로 기록한 PV(L1/S3)는 2티어 매핑으로 다시 판정한다.
		if r.Tier == Unmapped || r.Tier == Unknown {
			r.Tier, r.Pool, r.Reason = s.Mapping.ForRead(r.LogicalTier)
		}
		return r, nil
	}
	// 2) StorageClass 파라미터/라벨
	if r.StorageClass == "" {
		r.Reason = "PV·PVC에 StorageClass가 없어 티어 근거 없음"
		return r, nil
	}
	sc, err := s.Client.StorageV1().StorageClasses().Get(ctx, r.StorageClass, metav1.GetOptions{})
	if err != nil {
		r.Reason = "StorageClass 조회 실패: " + err.Error()
		return r, nil
	}
	raw := sc.Parameters["tier"]
	if raw == "" {
		raw = sc.Labels["storage.keti.io/tier"]
	}
	r.LogicalTier = s.Mapping.Normalize(raw)
	r.Basis = "storageclass-param"
	if r.LogicalTier == "" {
		r.Reason = fmt.Sprintf("StorageClass %s에 티어 파라미터 없음(tier=%q)", sc.Name, raw)
		return r, nil
	}
	r.Tier, r.Pool, r.Reason = s.Mapping.ForRead(r.LogicalTier)
	return r, nil
}

// LabelPlan은 PV 라벨 동기화 계획·결과다.
type LabelPlan struct {
	PVC     PVCRef
	PV      string
	Labels  map[string]string
	Applied bool
	Reason  string
}

func labelsFor(r Reading) map[string]string {
	return map[string]string{LabelTier: string(r.Tier), LabelPool: r.Pool, LabelSource: SourceSynthetic, LabelLogical: r.LogicalTier}
}

// SyncPVLabels는 SC 기반 판정 결과를 PV 라벨로 기록한다. apply=false면 계획만 반환한다(기본 dry-run).
// 라벨 외 필드(spec, 바인딩)는 바꾸지 않는다(merge patch로 metadata.labels만 수정).
func (s *Synthetic) SyncPVLabels(ctx context.Context, refs []PVCRef, apply bool) ([]LabelPlan, error) {
	var out []LabelPlan
	for _, ref := range refs {
		r, err := s.resolveFromStorageClass(ctx, ref)
		p := LabelPlan{PVC: ref, PV: r.PV}
		if err != nil {
			p.Reason = err.Error()
			out = append(out, p)
			continue
		}
		if r.PV == "" || r.Tier == Unknown {
			p.Reason = r.Reason
			out = append(out, p)
			continue
		}
		p.Labels = labelsFor(r)
		if apply {
			if err := s.patchLabels(ctx, r.PV, p.Labels); err != nil {
				return out, err
			}
			p.Applied = true
			log.Printf("[tier] PV %s labels %v (tier_source=synthetic, basis=%s)", r.PV, p.Labels, r.Basis)
		}
		out = append(out, p)
	}
	return out, nil
}

// resolveFromStorageClass는 기존 PV 라벨을 무시하고 SC 기준으로 판정한다(라벨 동기화용).
func (s *Synthetic) resolveFromStorageClass(ctx context.Context, ref PVCRef) (Reading, error) {
	pvc, pv, err := lookup(ctx, s.Client, ref.Namespace, ref.Name)
	if err != nil {
		return Reading{}, err
	}
	if pv == nil {
		return Reading{Tier: Unknown, Reason: "PVC가 아직 PV에 바인딩되지 않음"}, nil
	}
	clone := pv.DeepCopy()
	clone.Labels = nil
	tmp := &Synthetic{Client: s.Client, Mapping: s.Mapping}
	r, err := tmp.resolveWithPV(ctx, pvc, clone)
	return r, err
}

func (s *Synthetic) resolveWithPV(ctx context.Context, pvc *corev1.PersistentVolumeClaim, pv *corev1.PersistentVolume) (Reading, error) {
	r := Reading{Namespace: pvc.Namespace, PVC: pvc.Name, PV: pv.Name, Path: PVPath(pv), Source: SourceSynthetic, Tier: Unknown, StorageClass: scName(pvc, pv), Basis: "storageclass-param"}
	sc, err := s.Client.StorageV1().StorageClasses().Get(ctx, r.StorageClass, metav1.GetOptions{})
	if err != nil {
		r.Reason = "StorageClass 조회 실패: " + err.Error()
		return r, nil
	}
	raw := sc.Parameters["tier"]
	if raw == "" {
		raw = sc.Labels["storage.keti.io/tier"]
	}
	r.LogicalTier = s.Mapping.Normalize(raw)
	if r.LogicalTier == "" {
		r.Reason = fmt.Sprintf("StorageClass %s에 티어 파라미터 없음", sc.Name)
		return r, nil
	}
	r.Tier, r.Pool, r.Reason = s.Mapping.ForRead(r.LogicalTier)
	return r, nil
}

func (s *Synthetic) patchLabels(ctx context.Context, pv string, labels map[string]string) error {
	body, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"labels": labels}})
	_, err := s.Client.CoreV1().PersistentVolumes().Patch(ctx, pv, k8stypes.MergePatchType, body, metav1.PatchOptions{})
	return err
}

// Move는 synthetic 이동이다. 기본 dry-run, Execute=true일 때만 PV 라벨을 대상 풀로 바꾼다(물리 이동 없음).
func (s *Synthetic) Move(ctx context.Context, req MoveRequest) (MoveRecord, error) {
	now := time.Now().UTC()
	rec := MoveRecord{MigrationID: newMigrationID(req.Namespace, req.PVC, now), Namespace: req.Namespace, PVC: req.PVC, Trigger: req.Trigger, StartedAt: now, Source: SourceSynthetic, Note: SyntheticNote()}
	cur, err := s.ResolvePVC(ctx, req.Namespace, req.PVC)
	if err != nil {
		return rec, err
	}
	rec.Path, rec.FromTier, rec.FromPool = cur.Path, cur.Tier, cur.Pool
	pool, tier, fold, err := s.Mapping.ForWrite(req.Target)
	if err != nil {
		return rec, err
	}
	rec.ToPool, rec.ToTier, rec.FoldNote = pool, tier, fold
	if fold != "" {
		log.Printf("[tier] fold %s/%s: %s", req.Namespace, req.PVC, fold)
	}
	if cur.PV == "" {
		return rec, fmt.Errorf("pvc %s/%s is not bound: %s", req.Namespace, req.PVC, cur.Reason)
	}
	logical := s.Mapping.Normalize(req.Target)
	switch {
	case cur.Pool == pool && cur.Pool != "":
		rec.Status = StatusNoop
	case !req.Execute:
		rec.Status = StatusDryRun
	default:
		labels := map[string]string{LabelTier: string(tier), LabelPool: pool, LabelSource: SourceSynthetic, LabelLogical: logical}
		if err := s.patchLabels(ctx, cur.PV, labels); err != nil {
			rec.Status, rec.Error = StatusFailed, err.Error()
		} else {
			rec.Status = StatusCompleted
		}
	}
	rec.FinishedAt = time.Now().UTC()
	log.Printf("[tier] move %s %s/%s %s(%s)→%s(%s) status=%s source=synthetic", rec.MigrationID, req.Namespace, req.PVC, rec.FromTier, rec.FromPool, rec.ToTier, rec.ToPool, rec.Status)
	if s.History != nil {
		if err := s.History.Record(ctx, rec); err != nil {
			log.Printf("[tier] history record failed: %v", err)
		}
	}
	return rec, nil
}
