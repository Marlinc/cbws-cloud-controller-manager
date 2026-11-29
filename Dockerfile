FROM golang:1.27 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/marlinc/cbws-cloud-controller-manager/cbws.Version=${VERSION}" \
    -o /out/cbws-cloud-controller-manager ./cmd/cbws-cloud-controller-manager

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/cbws-cloud-controller-manager /usr/local/bin/cbws-cloud-controller-manager
ENTRYPOINT ["/usr/local/bin/cbws-cloud-controller-manager"]
