package configapi

import (
	"context"
	"errors"
	"testing"

	authnv1 "k8s.io/api/authentication/v1"
	authzv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// authFake 는 TokenReview·SubjectAccessReview 응답을 흉내낸다.
func authFake(t *testing.T, user string, authenticated bool, allow map[string]bool) *fake.Clientset {
	t.Helper()
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("create", "tokenreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		tr, ok := a.(k8stesting.CreateAction).GetObject().(*authnv1.TokenReview)
		if !ok {
			return false, nil, errors.New("not a TokenReview")
		}
		if tr.Spec.Token == "" {
			return true, nil, errors.New("empty token")
		}
		out := tr.DeepCopy()
		out.Status = authnv1.TokenReviewStatus{Authenticated: authenticated}
		if authenticated {
			out.Status.User = authnv1.UserInfo{Username: user, Groups: []string{"system:authenticated"}}
		}
		return true, out, nil
	})
	cs.PrependReactor("create", "subjectaccessreviews", func(a k8stesting.Action) (bool, runtime.Object, error) {
		sar, ok := a.(k8stesting.CreateAction).GetObject().(*authzv1.SubjectAccessReview)
		if !ok {
			return false, nil, errors.New("not a SubjectAccessReview")
		}
		out := sar.DeepCopy()
		out.Status = authzv1.SubjectAccessReviewStatus{Allowed: allow[sar.Spec.ResourceAttributes.Verb]}
		return true, out, nil
	})
	return cs
}

// 토큰이 없으면 401 이다(인증 없이 설정을 읽히지 않는다).
func TestAuthorizeRequiresToken(t *testing.T) {
	a := &KubeAuthorizer{Clientset: authFake(t, "u", true, map[string]bool{"get": true})}
	if _, err := a.Authorize(context.Background(), "", VerbGet); !errors.Is(err, ErrNoToken) {
		t.Fatalf("토큰 없음 → ErrNoToken, got %v", err)
	}
}

// 토큰이 유효하지 않으면 401.
func TestAuthorizeRejectsBadToken(t *testing.T) {
	a := &KubeAuthorizer{Clientset: authFake(t, "", false, map[string]bool{"get": true})}
	if _, err := a.Authorize(context.Background(), "junk", VerbGet); !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("인증 실패 → ErrUnauthenticated, got %v", err)
	}
}

// 조회 권한만 있는 계정은 조회는 되고 변경은 403 이다(역할 분리).
func TestAuthorizeSeparatesViewerFromEditor(t *testing.T) {
	viewer := &KubeAuthorizer{Clientset: authFake(t, "system:serviceaccount:keti:cfg-viewer", true,
		map[string]bool{"get": true, "update": false})}
	actor, err := viewer.Authorize(context.Background(), "tok", VerbGet)
	if err != nil {
		t.Fatalf("조회가 허용돼야 한다: %v", err)
	}
	if actor != "system:serviceaccount:keti:cfg-viewer" {
		t.Fatalf("actor=%q (이력에 남는 이름이다)", actor)
	}
	if _, err := viewer.Authorize(context.Background(), "tok", VerbUpdate); !errors.Is(err, ErrForbidden) {
		t.Fatalf("변경은 ErrForbidden 이어야 한다: %v", err)
	}

	editor := &KubeAuthorizer{Clientset: authFake(t, "system:serviceaccount:keti:cfg-editor", true,
		map[string]bool{"get": true, "update": true})}
	if _, err := editor.Authorize(context.Background(), "tok", VerbUpdate); err != nil {
		t.Fatalf("변경 권한이 있으면 통과: %v", err)
	}
}

// 쓰기 스위치는 기본 꺼짐이다(실증 기본값). 꺼져 있으면 권한이 있어도 변경하지 않는다.
func TestWriteEnabledDefaultsOff(t *testing.T) {
	if WriteEnabled(func(string) string { return "" }) {
		t.Fatal("기본값은 꺼짐이어야 한다")
	}
	if WriteEnabled(func(string) string { return "false" }) {
		t.Fatal("false 는 꺼짐")
	}
	for _, v := range []string{"true", "TRUE", "1", "yes", "on"} {
		if !WriteEnabled(func(k string) string {
			if k == EnvWriteEnabled {
				return v
			}
			return ""
		}) {
			t.Fatalf("%q 는 켜짐이어야 한다", v)
		}
	}
}
