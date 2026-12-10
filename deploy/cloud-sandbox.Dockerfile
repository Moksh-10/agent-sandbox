FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY . .
RUN CGO_ENABLED=0 go build -o /cloud-tool ./cmd/cloud-tool

FROM golang:1.26-bookworm
RUN groupadd --gid 10001 agent \
    && useradd --no-create-home --uid 10001 --gid 10001 agent \
    && install -d -o agent -g agent /workspace
COPY --from=build /cloud-tool /usr/local/bin/cloud-tool
ENV HOME=/tmp GOCACHE=/tmp/go-build GOPATH=/tmp/go
USER 10001:10001
