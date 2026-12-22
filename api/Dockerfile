# solti-api — REST API, built-in auth, bootstrap, provider orchestration
# (solti-oss spec §2, §10.1: compose/helm build from these Dockerfiles).
# Multi-stage Go build; the binary embeds the SQL migrations.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY api/ api/
COPY internal/ internal/
COPY migrations/ migrations/
RUN CGO_ENABLED=0 go build -trimpath -o /out/solti-api ./api/cmd/solti-api

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 solti
COPY --from=build /out/solti-api /usr/local/bin/solti-api
# /data receives /data/bootstrap-result.json (§5.2, mode 0600).
RUN mkdir -p /data && chown solti /data
VOLUME ["/data"]
USER solti
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/solti-api"]
