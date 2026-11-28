# syntax=docker/dockerfile:1
FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG SERVICE
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/app ./cmd/${SERVICE}
RUN mkdir /blobs

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
# Image store for development and CI (BLOB_DIR=/blobs). Owned by nonroot so a fresh named volume is writable.
COPY --from=build --chown=65532:65532 /blobs /blobs
USER nonroot:nonroot
ENTRYPOINT ["/app"]
