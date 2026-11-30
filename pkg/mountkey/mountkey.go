// Package mountkey는 노드 마운트 실증 라벨 규약(v2.9)이다 — policy-engine(mountkey.go)·패키지 storage-mount-probe.sh와 동일해야 한다.
//
//	mount.keti.apollo/<key>=ok|fail, mount.keti.apollo/<key>-probed-at=<Unix 초>, annotation mount.keti.apollo/<key>-reason
//	key = p-<provisioner/CSI driver> | path-<호스트 경로>
package mountkey

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

const (
	LabelPrefix  = "mount.keti.apollo/"
	ProbedSuffix = "-probed-at"
	ReasonSuffix = "-reason"
	maxLen       = 53
	// InTreeNFSProvisioner는 StorageClass가 없거나 알 수 없는 NFS PV의 실증 키 이름이다(policy-engine·프로브와 동일).
	InTreeNFSProvisioner = "kubernetes.io/nfs"
)

var invalid = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
var failedVolume = regexp.MustCompile(`for volume "([^"]+)"`)

// Key는 라벨 이름부로 쓸 수 있는 실증 키다.
func Key(kind, name string) string {
	s := strings.Trim(invalid.ReplaceAllString(name, "-"), "-._")
	if s == "" {
		s = "root"
	}
	key := kind + "-" + s
	if len(key) > maxLen {
		sum := sha256.Sum256([]byte(name))
		key = strings.TrimRight(key[:maxLen-9], "-._") + "-" + hex.EncodeToString(sum[:])[:8]
	}
	return key
}

// pvKey는 PV가 실제로 마운트되는 스토리지의 실증 키다(CSI driver / hostPath·local 경로 / StorageClass provisioner).
func pvKey(ctx context.Context, cs kubernetes.Interface, pvName string) (string, bool) {
	pv, err := cs.CoreV1().PersistentVolumes().Get(ctx, pvName, metav1.GetOptions{})
	if err != nil {
		return "", false
	}
	switch {
	case pv.Spec.CSI != nil:
		return Key("p", pv.Spec.CSI.Driver), true
	case pv.Spec.HostPath != nil:
		return Key("path", pv.Spec.HostPath.Path), true
	case pv.Spec.Local != nil:
		return Key("path", pv.Spec.Local.Path), true
	}
	if pv.Spec.StorageClassName != "" {
		if sc, err := cs.StorageV1().StorageClasses().Get(ctx, pv.Spec.StorageClassName, metav1.GetOptions{}); err == nil {
			return Key("p", sc.Provisioner), true
		}
	}
	if pv.Spec.NFS != nil {
		return Key("p", InTreeNFSProvisioner), true
	}
	return "", false
}

// PVKeyForVolume은 PV 이름으로 실증 키를 돌려준다(pkg/mountprobe 가 확인용 PVC 를 고를 때 쓴다).
func PVKeyForVolume(ctx context.Context, cs kubernetes.Interface, pvName string) (string, bool) {
	return pvKey(ctx, cs, pvName)
}

// ReportMountFailure는 파드의 FailedMount 이벤트를 찾아, 실패한 볼륨의 실증 키를 node에서 fail로 내린다.
// 마이그레이션 목적지가 마운트 사유로 실패했을 때 같은 노드로 재시도하지 않도록 하는 피드백 경로다.
// 반환: fail로 내린 키 목록.
func ReportMountFailure(ctx context.Context, cs kubernetes.Interface, ns, podName, node, migrationID string, now time.Time) ([]string, error) {
	evs, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: fields.OneTermEqualSelector("involvedObject.name", podName).String()})
	if err != nil {
		return nil, err
	}
	labels, annotations := map[string]string{}, map[string]string{}
	var keys []string
	for _, e := range evs.Items {
		if e.Reason != "FailedMount" || e.InvolvedObject.Name != podName {
			continue
		}
		m := failedVolume.FindStringSubmatch(e.Message)
		if m == nil {
			continue
		}
		key, ok := pvKey(ctx, cs, m[1])
		if !ok || labels[LabelPrefix+key] != "" {
			continue
		}
		msg := e.Message
		if len(msg) > 200 {
			msg = msg[:200]
		}
		labels[LabelPrefix+key] = "fail"
		labels[LabelPrefix+key+ProbedSuffix] = strconv.FormatInt(now.Unix(), 10)
		annotations[LabelPrefix+key+ReasonSuffix] = fmt.Sprintf("%s: FailedMount: %s", migrationID, msg)
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	patch, _ := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"labels": labels, "annotations": annotations}})
	if _, err := cs.CoreV1().Nodes().Patch(ctx, node, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
		return nil, err
	}
	return keys, nil
}
