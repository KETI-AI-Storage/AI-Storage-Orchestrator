package operatorhistory

import (
	"os"
	"strings"
	"testing"
)

func TestHistorySurvivesReopen(t *testing.T) {
	path := t.TempDir() + "/history.jsonl"
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Entry{WorkloadID: "ns/job", Namespace: "ns", Action: "migrate", Result: "succeeded", Reason: "pressure"})
	s.Record(Entry{WorkloadID: "ns/other", Action: "scale", Result: "rolled-back"})
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := again.ByWorkload("ns/job")
	if len(got) != 1 || got[0].Result != "succeeded" || got[0].Reason != "pressure" {
		t.Fatalf("history = %+v", got)
	}
}

func TestHistoryKeepsConditionBasisAndRollback(t *testing.T) {
	path := t.TempDir() + "/history.jsonl"
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	rolled := false
	s.Record(Entry{
		WorkloadID: "ns/job", Namespace: "ns", Action: "migrate", Result: "success",
		ExecutionCondition: "workload_type=Pod", JudgmentBasis: "completed on keti-x11dpi-n-t",
		RolledBack: &rolled,
	})
	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := again.ByWorkload("ns/job")
	if len(got) != 1 || got[0].ExecutionCondition != "workload_type=Pod" ||
		got[0].JudgmentBasis != "completed on keti-x11dpi-n-t" || got[0].RolledBack == nil || *got[0].RolledBack {
		t.Fatalf("history = %+v", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, key := range []string{`"execution_condition"`, `"judgment_basis"`, `"rolled_back":false`} {
		if !strings.Contains(text, key) {
			t.Fatalf("line missing %s: %s", key, text)
		}
	}
}

func TestEmptyPathDoesNotNeedAFile(t *testing.T) {
	s, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	s.Record(Entry{WorkloadID: "ns/job", Action: "cache", Result: "succeeded"})
	if len(s.ByWorkload("ns/job")) != 1 {
		t.Fatal("memory record missing")
	}
}
