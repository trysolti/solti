FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY tools/wsprobe/ tools/wsprobe/
RUN CGO_ENABLED=0 go build -trimpath -o /out/wsprobe ./tools/wsprobe

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=build /out/wsprobe /usr/local/bin/wsprobe
USER 10001
ENTRYPOINT ["/usr/local/bin/wsprobe"]
