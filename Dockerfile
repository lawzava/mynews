# Compile app binary
FROM golang:1.26.12-alpine@sha256:d8fb4fff81351d1107e8cf6e1e542e556dcb78bb55e70631c65813e4a4e685dd AS build-env

WORKDIR /build

COPY . .

RUN CGO_ENABLED=0 GOOS=linux go install -installsuffix cgo  -ldflags '-extldflags "-static"' ./cmd/...

# Run app in scratch
FROM scratch

COPY --from=build-env /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build-env /go/bin /app

ENV PATH="/app:${PATH}"

CMD ["mynews"]
