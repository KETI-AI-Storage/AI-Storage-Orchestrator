// gluesys-mock-server는 Gluesys 데이터 플레인 API 의 **KETI 가정 모의 서버**다(v2.13, 시험 전용).
//
// 실제 Gluesys API 가 아니다. 경로·필드는 KETI 가정(assumed-api v0, pkg/storagebackend/gluesysmock)이며
// Gluesys 확인 후 바뀐다. 모든 응답에 X-KETI-Mock 헤더와 data_origin=mock 이 붙는다.
// orchestrator 는 STORAGE_BACKEND_ADAPTER=gluesys-mock + GLUESYS_MOCK_ENDPOINT 로만 이 서버에 붙는다.
//
// 환경 변수: PORT(기본 8090), MOCK_FIXTURE(모의 값 JSON, 비우면 내장 기본값), MOCK_LOG_INTERVAL(요청 수 로그 주기, 기본 60s).
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ai-storage-orchestrator/pkg/storagebackend/gluesysmock"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8090"
	}
	fx, err := gluesysmock.LoadFixture(os.Getenv("MOCK_FIXTURE"))
	if err != nil {
		log.Fatalf("[GLUESYS-MOCK] %v", err)
	}
	interval := 60 * time.Second
	if raw := os.Getenv("MOCK_LOG_INTERVAL"); raw != "" {
		if d, perr := time.ParseDuration(raw); perr == nil && d > 0 {
			interval = d
		}
	}
	s := gluesysmock.NewServer(fx, nil)
	srv := &http.Server{Addr: ":" + port, Handler: s, ReadHeaderTimeout: 10 * time.Second}

	log.Printf("[GLUESYS-MOCK] start port=%s data_origin=%s api=%q", port, gluesysmock.DataOrigin, gluesysmock.APIAssumption)
	log.Printf("[GLUESYS-MOCK] fixture note=%q nodes=%d default_node=%t volumes=%d default_volume=%t",
		fx.Note, len(fx.Nodes), fx.DefaultNode != nil, len(fx.Volumes), fx.DefaultVolume != nil)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				log.Printf("[GLUESYS-MOCK] requests=%v hints=%d", s.Requests(), len(s.Hints()))
			}
		}
	}()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("[GLUESYS-MOCK] %v", err)
	}
	log.Printf("[GLUESYS-MOCK] stopped requests=%v hints=%d", s.Requests(), len(s.Hints()))
}
