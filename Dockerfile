# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

FROM build AS test
RUN apk add --no-cache gcc musl-dev \
 && test -z "$(gofmt -l .)" \
 && go vet ./... \
 && CGO_ENABLED=1 go test -race ./...

FROM build AS compile
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/executor ./cmd/executor

FROM alpine:3.25
RUN apk upgrade --no-cache && apk add --no-cache docker-cli docker-cli-compose ca-certificates \
 && addgroup -S -g 10001 executor && adduser -S -u 10001 -G executor executor \
 && mkdir -p /var/lib/executor /tmp/docker-config && chown executor:executor /var/lib/executor
COPY --from=compile /out/executor /usr/local/bin/executor
USER 10001:10001
ENV EXECUTOR_ADDR=:8091 DOCKER_CONFIG=/tmp/docker-config
EXPOSE 8091
HEALTHCHECK --interval=30s --timeout=3s CMD wget -q -O /dev/null http://127.0.0.1:8091/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/executor"]
