// gluesys-fixtures는 글루시스 Redis 연동 시험용 fixture 를 만든다.
//
//	go run ./cmd/gluesys-fixtures -out pkg/gluesysredis/testdata/gluesys-v1
//	go run ./cmd/gluesys-fixtures -out ./fixtures/gluesys-v1
//
// 값은 2026-11-19 실증 시험으로 확인된 실측값이다(작업 keti-lustre-probe-02).
// 생성기 하나가 정본이므로 저장소 안 사본과 다른 위치의 사본이 갈라지지 않는다.
// 실제 폴링 기록(poll.jsonl)은 이 생성기가 만들지 않는다 — 실측 파일을 따로 복사한다.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"ai-storage-orchestrator/pkg/gluesysredis"
)

func main() {
	out := flag.String("out", "", "fixture 를 쓸 디렉터리")
	flag.Parse()
	if *out == "" {
		log.Fatal("-out 필요")
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}
	for name, body := range gluesysredis.FixtureFiles() {
		path := filepath.Join(*out, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("wrote %s (%d bytes)\n", path, len(body))
	}
	readme := filepath.Join(*out, "README.md")
	if err := os.WriteFile(readme, []byte(gluesysredis.FixtureREADME), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("wrote %s\n", readme)
}
