FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27.5 AS builder
ARG TARGETARCH

WORKDIR /gl
COPY go.mod go.mod
COPY go.sum go.sum
COPY cmd/ cmd/
COPY internal/ internal/
ARG version=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -a -trimpath -buildvcs=false -o gl \
    -ldflags "-s -w -X main.version=${version}" github.com/gardenlinux/gl/cmd

FROM docker.io/library/debian:forky-20261218-slim
WORKDIR /
RUN export DEBIAN_FRONTEND=noninteractive && \
    apt-get update && \
    apt-get --no-install-suggests --no-install-recommends -o Dpkg::Options::="--force-confnew" --allow-downgrades --allow-remove-essential \
    --allow-change-held-packages -fuy install \
    \
    ca-certificates \
    uidmap \
    \
    && \
    apt-get clean && \
    rm -rf /var/lib/apt/lists/*

ENTRYPOINT ["/gl"]
COPY --from=builder /gl/gl .

USER 65532:65532
