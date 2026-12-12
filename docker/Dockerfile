# ---- build -------------------------------------------------------------
FROM golang:1.27-alpine AS build
WORKDIR /src

# Download modules first for better layer caching. (Plain RUN steps keep the
# file compatible with both BuildKit and the legacy builder.)
COPY app/go.mod app/go.sum* ./
RUN go mod download

COPY app/ ./
# Unit tests run as part of the image build so a broken build never ships.
RUN CGO_ENABLED=0 go test ./... \
 && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/copperforge ./cmd/copperforge

# Pre-create the data directory owned by the distroless "nonroot" user so a
# fresh named volume inherits the right ownership.
RUN mkdir -p /out/data

# ---- runtime -----------------------------------------------------------
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/copperforge /usr/local/bin/copperforge
COPY --from=build --chown=65532:65532 /out/data /data

ENV AGENTFLOW_ADDR=:8080 \
    AGENTFLOW_DATA_DIR=/data
USER 65532:65532
EXPOSE 8080
VOLUME ["/data"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/copperforge", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/copperforge"]
CMD ["serve"]
