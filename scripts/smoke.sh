#!/bin/sh
# Prueba de humo real (docker + docker compose reales). Requiere Docker en el host y acceso a Docker Hub.
# Uso (desde la raiz del repo, p. ej. en Git Bash/Linux):  sh scripts/smoke.sh
# En PowerShell: ver README ("Prueba de humo real").
set -eu
docker run --rm -v "$PWD:/src" -w /src -e CGO_ENABLED=0 golang:1.23 \
  go test -c -tags smoke -o /src/.smoke.test ./internal/smoke
docker run --rm -v "$PWD:/src" -v /var/run/docker.sock:/var/run/docker.sock -w /src/internal/smoke alpine:3.20 sh -c \
  'apk add --no-cache -q docker-cli docker-cli-compose && /src/.smoke.test -test.v -test.timeout 15m'
rm -f .smoke.test
