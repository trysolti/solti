# solti-scheduler — session dispatch, cron ticks, idle-kill, teardown
# (solti-oss spec §2, §8).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY migrations/ migrations/
COPY scheduler/ scheduler/
RUN CGO_ENABLED=0 go build -trimpath -o /out/solti-scheduler ./scheduler/cmd/solti-scheduler

FROM alpine:3.21
RUN apk add --no-cache ca-certificates && adduser -D -u 10001 solti
COPY --from=build /out/solti-scheduler /usr/local/bin/solti-scheduler
USER solti
ENTRYPOINT ["/usr/local/bin/solti-scheduler"]
