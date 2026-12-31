# Tokenizer service image for E2E tests: the production kthena-tokenizer
# binary with the renderer stub in place of `vllm launch render`.
FROM golang:1.27.4 AS builder
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace

COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY cmd/ cmd/
COPY pkg/ pkg/
COPY client-go/ client-go/
COPY test/e2e/tokenizer-renderer-stub/ test/e2e/tokenizer-renderer-stub/

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o kthena-tokenizer cmd/kthena-tokenizer/main.go
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -o tokenizer-renderer-stub ./test/e2e/tokenizer-renderer-stub

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /workspace/kthena-tokenizer /usr/local/bin/kthena-tokenizer
COPY --from=builder /workspace/tokenizer-renderer-stub /usr/local/bin/tokenizer-renderer-stub
USER 65532:65532

ENV VLLM_RENDER_COMMAND=/usr/local/bin/tokenizer-renderer-stub

ENTRYPOINT ["/usr/local/bin/kthena-tokenizer"]
