# webhooksink — static Go binary on scratch (G-CRON harness receiver;
# receives §9.1 completion webhooks only, no outbound traffic).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY tools/webhooksink/ tools/webhooksink/
RUN CGO_ENABLED=0 go build -trimpath -o /out/webhooksink ./tools/webhooksink

FROM scratch
COPY --from=build /out/webhooksink /usr/local/bin/webhooksink
USER 10001
EXPOSE 8092
ENTRYPOINT ["/usr/local/bin/webhooksink"]
