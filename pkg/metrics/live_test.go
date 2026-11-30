package metrics

import "testing"

// 공개 전에는 nil(기동 값을 쓰라는 뜻), 공개 뒤에는 그 값이다. 공개한 쪽이 원본을 고쳐도 영향이 없다.
func TestLiveRulesPublish(t *testing.T) {
	if Live() != nil {
		t.Skip("다른 시험이 이미 공개했다")
	}
	r := InefficiencyRules{Version: "v-a"}
	StoreLive(&r)
	got := Live()
	if got == nil || got.Version != "v-a" {
		t.Fatalf("공개된 값을 기대했으나 %+v", got)
	}
	r.Version = "v-b"
	if Live().Version != "v-a" {
		t.Fatal("공개된 스냅샷은 원본 변경에 흔들리지 않아야 한다")
	}
	StoreLive(nil)
	if Live().Version != "v-a" {
		t.Fatal("nil 공개는 무시해야 한다")
	}
}
