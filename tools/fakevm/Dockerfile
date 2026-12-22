# fakevm — the fake-VM agent-loop probe image (change 003 §2 item 5):
# carries the REAL §7.2 worker bootstrap binary (soltivm-init) + the
# driver that closes the §7.1 loop (bootstrap pull → tunnel → turn →
# chat upload → finish) against the in-cluster api/gateway.
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cli/cmd/soltivm-init/ cli/cmd/soltivm-init/
COPY tools/fakevm/ tools/fakevm/
RUN CGO_ENABLED=0 go build -trimpath -o /out/soltivm-init ./cli/cmd/soltivm-init \
 && CGO_ENABLED=0 go build -trimpath -o /out/fakevm ./tools/fakevm

FROM alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=build /out/soltivm-init /usr/local/bin/soltivm-init
COPY --from=build /out/fakevm /usr/local/bin/fakevm
# The bundle path lives on the writable tmpfs; both binaries run
# unprivileged (no inbound ports anywhere, §7.2).
USER 10001
ENTRYPOINT ["/usr/local/bin/fakevm"]
