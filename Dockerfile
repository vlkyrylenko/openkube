FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o controller ./cmd/controller

FROM alpine:3.25

RUN apk add --no-cache ca-certificates

COPY --from=builder /build/controller /usr/local/bin/controller

USER 65532:65532

ENTRYPOINT ["controller"]
