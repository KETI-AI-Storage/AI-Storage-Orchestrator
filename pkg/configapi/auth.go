package configapi

import (
	"context"
	"errors"
	"fmt"
	"strings"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// 인증·인가는 자체 계정을 만들지 않고 쿠버네티스를 그대로 쓴다.
//
// 호출자는 ServiceAccount 토큰을 Authorization: Bearer 로 보낸다. API 는
//   - TokenReview 로 신원(누가)을 확인하고,
//   - SubjectAccessReview 로 권한(조회/변경)을 확인한다.
//
// 권한의 대상은 가상 리소스 aistorageconfigs.ai-storage.keti 다. 조회 = get, 변경 = update.
// 배포되는 ClusterRole 은 두 개다: ai-storage-config-viewer(get,list), ai-storage-config-editor(get,list,update).
// 실증에는 viewer 만 바인딩한다.
const (
	// VerbGet 은 조회(및 검증 dry-run)에 필요한 권한이다.
	VerbGet = "get"
	// VerbUpdate 는 변경에 필요한 권한이다.
	VerbUpdate = "update"

	// EnvWriteEnabled 는 변경 허용 스위치다. 기본 꺼짐.
	EnvWriteEnabled = "CONFIG_API_WRITE_ENABLED"
	// EnvAuthNamespace 는 권한 확인에 쓰는 네임스페이스다.
	EnvAuthNamespace = "CONFIG_API_AUTH_NAMESPACE"
)

var (
	// ErrNoToken: Authorization 헤더가 없다(401).
	ErrNoToken = errors.New("no bearer token")
	// ErrUnauthenticated: 토큰이 유효하지 않다(401).
	ErrUnauthenticated = errors.New("token not authenticated")
	// ErrForbidden: 신원은 확인됐지만 권한이 없다(403).
	ErrForbidden = errors.New("not allowed")
	// ErrWriteDisabled: 쓰기 스위치가 꺼져 있다(403). 권한이 있어도 바꾸지 않는다.
	ErrWriteDisabled = errors.New("config API writes are disabled (" + EnvWriteEnabled + "=false)")
)

// Authorizer 는 토큰으로 신원과 권한을 확인하고 이력에 남길 이름(actor)을 돌려준다.
type Authorizer interface {
	Authorize(ctx context.Context, token, verb string) (actor string, err error)
}

// KubeAuthorizer 는 TokenReview·SubjectAccessReview 로 확인한다.
type KubeAuthorizer struct {
	Clientset kubernetes.Interface
	// Namespace 는 권한 확인 대상 네임스페이스다(비면 keti).
	Namespace string
}

// Authorize 는 토큰을 확인한 뒤 그 주체가 verb 를 할 수 있는지 본다.
func (a *KubeAuthorizer) Authorize(ctx context.Context, token, verb string) (string, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", ErrNoToken
	}
	if a == nil || a.Clientset == nil {
		return "", errors.New("authorizer not configured")
	}
	tr, err := a.Clientset.AuthenticationV1().TokenReviews().Create(ctx, &authnv1.TokenReview{
		Spec: authnv1.TokenReviewSpec{Token: token},
	}, metav1.CreateOptions{})
	if err != nil {
		return "", fmt.Errorf("token review: %w", err)
	}
	if !tr.Status.Authenticated || strings.TrimSpace(tr.Status.User.Username) == "" {
		return "", ErrUnauthenticated
	}
	actor := tr.Status.User.Username
	ns := strings.TrimSpace(a.Namespace)
	if ns == "" {
		ns = "keti"
	}
	sar, err := a.Clientset.AuthorizationV1().SubjectAccessReviews().Create(ctx, &authzv1.SubjectAccessReview{
		Spec: authzv1.SubjectAccessReviewSpec{
			User:   actor,
			Groups: tr.Status.User.Groups,
			UID:    tr.Status.User.UID,
			ResourceAttributes: &authzv1.ResourceAttributes{
				Group:     AIStorageConfigGVR.Group,
				Version:   AIStorageConfigGVR.Version,
				Resource:  AIStorageConfigGVR.Resource,
				Namespace: ns,
				Verb:      verb,
			},
		},
	}, metav1.CreateOptions{})
	if err != nil {
		return actor, fmt.Errorf("access review: %w", err)
	}
	if !sar.Status.Allowed {
		return actor, fmt.Errorf("%w: %s %s (%s)", ErrForbidden, verb, AIStorageConfigGVR.Resource, sar.Status.Reason)
	}
	return actor, nil
}

// WriteEnabled 는 변경 허용 스위치다. 기본 꺼짐 — 모르고 켜지는 일이 없어야 한다.
func WriteEnabled(getenv func(string) string) bool {
	if getenv == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(getenv(EnvWriteEnabled))) {
	case "true", "1", "yes", "on":
		return true
	}
	return false
}
