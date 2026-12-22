# solti-session-gateway — worker WSS tunnel + viewer relay + Redis
# Pub/Sub cross-pod bridge (solti-oss spec §2, §7.3, §10.2).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY session-gateway/ session-gateway/
RUN CGO_ENABLED=0 go build -trimpath -o /out/solti-session-gateway ./session-gateway/cmd/solti-session-gateway

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 solti
COPY --from=build /out/solti-session-gateway /usr/local/bin/solti-session-gateway
USER solti
EXPOSE 8090
ENTRYPOINT ["/usr/local/bin/solti-session-gateway"]
