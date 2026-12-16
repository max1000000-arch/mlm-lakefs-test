# Round 3. The patch and entrypoint come from the named build context r3sut (this directory), the source from the lakeFS checkout.
# lakeFS v1.88.0 built from source with Antithesis instrumentation (context: lakeFS repo root).
FROM golang:1-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=r3sut antithesis.patch /antithesis.patch
RUN git apply /antithesis.patch
RUN go get github.com/antithesishq/antithesis-sdk-go@latest \
 && go install github.com/antithesishq/antithesis-sdk-go/tools/antithesis-go-toolexec@latest
ENV CGO_ENABLED=1
RUN mkdir -p /out && ANTITHESIS_SKIP_CATALOG=1 go build -toolexec=antithesis-go-toolexec \
    -ldflags "-X github.com/treeverse/lakefs/pkg/version.Version=1.88.0" -o /out/lakefs ./cmd/lakefs
RUN test "$(go tool nm /out/lakefs | grep -c 'voidstarHandler).init_coverage')" -gt 0

FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl jq postgresql-client procps \
 && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/lakefs /app/lakefs
COPY --from=build /symbols /symbols
COPY --from=r3sut entry.sh /app/entry.sh
RUN chmod 755 /app/entry.sh && mkdir -p /data/blocks
ENV PATH=/app:$PATH
EXPOSE 8000
ENTRYPOINT ["/app/entry.sh"]
