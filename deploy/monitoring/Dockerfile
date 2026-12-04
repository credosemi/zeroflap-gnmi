# Build the zf-gnmi server, the mlxreg simulator and zfctl as static
# binaries, then ship them in a minimal image. Used by the monitoring stack to
# run a hardware-free, simulated gNMI server.
FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/zf-gnmi ./cmd/zf-gnmi \
 && go build -trimpath -ldflags="-s -w" -o /out/mlxreg-sim ./cmd/mlxreg-sim \
 && go build -trimpath -ldflags="-s -w" -o /out/zfctl ./cmd/zfctl

FROM alpine:3.20
RUN adduser -D -u 10001 credo
COPY --from=build /out/zf-gnmi /usr/local/bin/zf-gnmi
COPY --from=build /out/mlxreg-sim /usr/local/bin/mlxreg-sim
COPY --from=build /out/zfctl /usr/local/bin/zfctl
USER credo
# The daemon keeps zf-gnmi-data/ (config.yaml, state.db) in its working
# directory, so run it from one the credo user can write: interface modes and
# event-log cursors then survive `docker compose restart`.
WORKDIR /home/credo
EXPOSE 9339
ENTRYPOINT ["/usr/local/bin/zf-gnmi"]
