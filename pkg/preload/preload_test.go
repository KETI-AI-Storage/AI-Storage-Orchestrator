// Package preload는 사전 적재 계획의 기본 꺼짐과 mock·대기 경로를 시험한다.
//
// Author: 미정 <미정@localhost>
// Created: 2026-10-30
package preload

import "testing"

func TestOffByDefault(t *testing.T) {
	var sink []Record
	status, err := Run("", Request{Volume: "vol", TargetNode: "n2"}, &sink)
	if err != nil || status != "" || len(sink) != 0 {
		t.Fatalf("off: %q %v %d", status, err, len(sink))
	}
}

func TestMockRecordsAndGluesysDoesNotCopy(t *testing.T) {
	var sink []Record
	status, err := FromAnnotations("mock", "job", "ns", "vol-a", map[string]string{
		AnnSource: "n1", AnnTarget: "n2",
	}, &sink)
	if err != nil || len(sink) != 1 || sink[0].Request.TargetNode != "n2" || sink[0].Status != "mock" {
		t.Fatalf("mock: %q %v %+v", status, err, sink)
	}
	status, err = Run("gluesys", Request{Volume: "vol-a", TargetNode: "n2"}, &sink)
	if err != nil || status != "글루시스 대기" || len(sink) != 1 {
		t.Fatalf("gluesys must not record a copy: %q %v %d", status, err, len(sink))
	}
	if _, err := Run("mystery", Request{}, nil); err == nil {
		t.Fatal("unknown mode must fail")
	}
}
