package apis

// INT-06·OPS-07: 오퍼레이터 이력(실행 조건·판단 근거·결과·롤백 여부)을 워크로드 식별자로 조회한다.
// 이력은 orchestration_feedback.go 가 이미 operatorhistory 에 기록한다(ORCHESTRATOR_OPERATOR_HISTORY_PATH 가 있으면 파일에도).
// 이 핸들러는 읽기만 한다.

import (
	"net/http"
	"strings"

	"ai-storage-orchestrator/pkg/operatorhistory"
	"github.com/gin-gonic/gin"
)

func (h *Handler) historyStore() *operatorhistory.Store {
	if h.operatorHistory != nil {
		return h.operatorHistory
	}
	return operatorhistory.Shared()
}

// GET /api/v1/operator-history?namespace=<ns>&name=<pod>
func (h *Handler) getOperatorHistory(c *gin.Context) {
	ns, name := strings.TrimSpace(c.Query("namespace")), strings.TrimSpace(c.Query("name"))
	if ns == "" || name == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "namespace and name are required"})
		return
	}
	id := ns + "/" + name
	rows := h.historyStore().ByWorkload(id)
	if rows == nil {
		rows = []operatorhistory.Entry{}
	}
	c.JSON(http.StatusOK, gin.H{"workload_id": id, "count": len(rows), "entries": rows})
}
