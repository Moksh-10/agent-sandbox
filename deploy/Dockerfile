# One image recipe for every service:
#   docker build -f deploy/Dockerfile --build-arg SERVICE=harness -t sb-harness .
# SERVICE is a directory under cmd/ (session-service, dispatch, harness, sandbox-worker).
FROM golang:1.23-alpine AS build
ARG SERVICE
WORKDIR /src
COPY . .
RUN test -n "$SERVICE" && CGO_ENABLED=0 go build -trimpath -o /service ./cmd/${SERVICE}

FROM alpine:3.20
# grep/ripgrep: the worker's grep tool. Harmless in the other images.
RUN apk add --no-cache ca-certificates grep ripgrep \
    && adduser -D -u 10001 app
# A writable HOME for tools the agent runs; nothing else needs to be writable.
ENV HOME=/tmp
COPY --from=build /service /service
USER app
ENTRYPOINT ["/service"]
