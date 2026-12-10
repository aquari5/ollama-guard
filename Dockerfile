FROM --platform=$BUILDPLATFORM golang:1.27 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -ldflags "-s -w -X main.version=$VERSION" -o /out/ollama-guard . && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/ollama-guard /usr/local/bin/ollama-guard
COPY --from=build --chown=65532:65532 /out/data /data
ENV OLLAMA_GUARD_DB=/data/guard.db \
    OLLAMA_GUARD_LISTEN=:11435 \
    OLLAMA_GUARD_UPSTREAM=http://ollama:11434
VOLUME /data
EXPOSE 11435
USER nonroot
ENTRYPOINT ["/usr/local/bin/ollama-guard"]
CMD ["serve"]
