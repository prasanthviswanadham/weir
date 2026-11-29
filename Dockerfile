# syntax=docker/dockerfile:1
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
ARG COMMIT=none
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/prasanthviswanadham/weir/internal/version.Version=${VERSION} -X github.com/prasanthviswanadham/weir/internal/version.Commit=${COMMIT}" \
    -o /out/weir ./cmd/weir

FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/weir /usr/local/bin/weir
USER 65532:65532
WORKDIR /var/lib/weir
ENTRYPOINT ["/usr/local/bin/weir"]
CMD ["run", "--config", "/etc/weir/weir.yaml"]
