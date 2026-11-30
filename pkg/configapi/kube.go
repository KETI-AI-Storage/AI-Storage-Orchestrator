package configapi

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/api/errors"
	corev1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// AIStorageConfigGVR 는 스케줄러 플러그인 가중치 CR 이다(읽기 전용으로만 쓴다).
var AIStorageConfigGVR = schema.GroupVersionResource{Group: "ai-storage.keti", Version: "v1", Resource: "aistorageconfigs"}

// KubeBackend 는 파일·ConfigMap·CR 을 실제로 읽는다. 쓰기는 ConfigMapWriter 가 한다(T4).
type KubeBackend struct {
	Clientset kubernetes.Interface
	Dynamic   dynamic.Interface
}

// ReadFile 은 마운트된 설정 파일을 읽는다(모듈이 읽는 바로 그 경로).
func (b *KubeBackend) ReadFile(path string) ([]byte, error) { return os.ReadFile(path) }

// ReadConfigMap 은 ConfigMap 의 data 를 읽는다. 없으면 found=false 이고 에러가 아니다.
func (b *KubeBackend) ReadConfigMap(ctx context.Context, namespace, name string) (map[string]string, bool, error) {
	if b.Clientset == nil || namespace == "" || name == "" {
		return nil, false, nil
	}
	cm, err := b.Clientset.CoreV1().ConfigMaps(namespace).Get(ctx, name, corev1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return cm.Data, true, nil
}

// ReadCR 은 AIStorageConfig CR 을 읽는다. CRD 나 CR 이 없으면 found=false 이고 에러가 아니다
// (실증·4.82 에는 CRD 가 설치돼 있지 않다 — 그 사실을 조회 결과로 말한다).
func (b *KubeBackend) ReadCR(ctx context.Context, namespace, name string) ([]byte, bool, error) {
	if b.Dynamic == nil || name == "" {
		return nil, false, nil
	}
	obj, err := b.Dynamic.Resource(AIStorageConfigGVR).Namespace(namespace).Get(ctx, name, corev1.GetOptions{})
	if err != nil {
		if errors.IsNotFound(err) || errors.IsForbidden(err) || isNoKind(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	spec, found, err := unstructuredSpec(obj.Object)
	if err != nil || !found {
		return nil, false, err
	}
	body, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return nil, false, err
	}
	return body, true, nil
}

// isNoKind 는 CRD 미설치처럼 "그 종류 자체가 없다"는 응답을 가려낸다.
func isNoKind(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, sub := range []string{"could not find the requested resource", "no matches for kind", "server doesn't have a resource type"} {
		if strings.Contains(msg, sub) {
			return true
		}
	}
	return false
}

func unstructuredSpec(obj map[string]interface{}) (interface{}, bool, error) {
	spec, ok := obj["spec"]
	if !ok {
		return nil, false, nil
	}
	return spec, true, nil
}
