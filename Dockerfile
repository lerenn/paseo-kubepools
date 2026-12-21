FROM golang:1.24-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY cmd/ ./cmd/
COPY internal/ ./internal/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/ \
  ./cmd/controller ./cmd/gateway ./cmd/mcp-relay \
  ./cmd/session-bootstrap ./cmd/retire-fenced ./cmd/parking-authority

FROM scratch
COPY --from=build /out/parking-authority /paseo-parking-authority
COPY --from=build /out/controller /paseo-controller
COPY --from=build /out/gateway /paseo-gateway
COPY --from=build /out/mcp-relay /paseo-mcp-relay
COPY --from=build /out/session-bootstrap /paseo-session-bootstrap
COPY --from=build /out/retire-fenced /paseo-retire-fenced
COPY charts/paseo-kubepools/files/docker-sidecar.json /charts/paseo-kubepools/files/docker-sidecar.json
COPY charts/paseo-kubepools/files/mcp-relay.json /charts/paseo-kubepools/files/mcp-relay.json
USER 1000:1000
ENTRYPOINT ["/paseo-controller"]
