# 글루시스 Redis 연동 fixture (gluesys-v1)

2026-11-19 실증 시험 실측값으로 만든 시험 입력이다. 생성기는
`go run ./cmd/gluesys-fixtures -out <dir>` 하나이므로 사본끼리 갈라지지 않는다.

- `ts-*.resp`  : TS.RANGE 응답(RESP 바이트). 구간은 04:24:00~04:31:00.
- `json-*.resp`: JSON.GET 응답(RESP bulk string).
- `meta-job.json` / `io-events-window*.json` : 사람이 읽기 위한 원본 문서.

주의
- 티어별 키(`…device_read_bytes.HDD`)는 전체 키와 같은 값이다. 둘을 더하면 2배가 된다.
- `device_*_bytes` 는 first_seen(2026-11-19T04:24:47Z) 이후 처음 두 수집 구간이 기준값으로만
  쓰여 I/O 가 빠져 있다. 전체 구간 fixture 는 그 구간을 포함하므로 partial 로 판정되는 것이 정상이다.
- 실제 폴링 기록 `poll.jsonl` 은 생성기가 만들지 않는다. 실측 파일을 따로 복사해 둔다(지어내지 않는다).
- 비밀번호·토큰은 fixture 에 넣지 않는다.
