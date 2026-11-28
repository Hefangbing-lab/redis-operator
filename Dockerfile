ARG GO_BUILDER_IMAGE=golang:1.22
ARG BASE_IMAGE=gcr.io/distroless/static:nonroot

# Build the manager binary.
#
# The base images and the module proxy are build arguments, so that the build
# can be pointed at a mirror when docker.io / gcr.io / proxy.golang.org are not
# reachable. The defaults are the upstream ones, a plain "docker build ." keeps
# working unchanged.
#
#   docker build \
#     --build-arg GO_BUILDER_IMAGE=docker.m.daocloud.io/library/golang:1.22 \
#     --build-arg BASE_IMAGE=m.daocloud.io/gcr.io/distroless/static:nonroot \
#     --build-arg GOPROXY=https://goproxy.cn,direct \
#     -t localhost:5000/redis-operator:v1 .
FROM ${GO_BUILDER_IMAGE} AS builder
ARG GOPROXY=https://proxy.golang.org,direct
ENV GOPROXY=${GOPROXY}
ARG TARGETOS
ARG TARGETARCH
WORKDIR /workspace

# Run `go mod tidy` once locally before building the image: it writes go.sum,
# which the build needs for module verification.
COPY go.mod go.mod
COPY go.sum go.sum
RUN go mod download

COPY cmd/ cmd/
COPY api/ api/
COPY internal/ internal/
COPY pkg/ pkg/

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} \
    go build -a -o manager cmd/main.go

# Use distroless as the minimal base image to package the manager binary.
# Refer to https://github.com/GoogleContainerTools/distroless for more details.
FROM ${BASE_IMAGE}
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
