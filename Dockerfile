# 오케스트레이터 바이너리를 빌드하고 비루트 런타임 이미지에 넣는다.
FROM golang:1.21-alpine AS builder

WORKDIR /app

# 모듈의 Git 의존성을 받을 수 있어야 한다.
RUN apk add --no-cache git

COPY go.mod go.sum ./

RUN go mod download

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go build -a -installsuffix cgo -o main ./cmd/main.go

FROM alpine:latest

RUN apk --no-cache add ca-certificates

RUN adduser -D -s /bin/sh orchestrator

WORKDIR /app

# 비루트 실행 사용자가 접근할 수 있는 경로에 바이너리를 둔다.
COPY --from=builder /app/main .

# 비루트 실행 사용자가 규칙 파일을 읽을 수 있도록 절대경로에 둔다.
COPY configs/ /configs/
ENV DIAGNOSIS_RULES_PATH=/configs/diagnosis-rules-v1.yaml \
    MIGRATION_EFFECT_RULES_PATH=/configs/effect-rules-v1.yaml \
    MATCH_WEIGHTS_PATH=/configs/match-weights-v1.yaml

# 실행 파일 소유권을 서비스 사용자에게 준다.
RUN chown orchestrator:orchestrator main

USER orchestrator

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:8080/health || exit 1

CMD ["./main"]
