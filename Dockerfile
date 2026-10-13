FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o controller ./cmd/controller \
	&& CGO_ENABLED=0 GOOS=linux go build -o openkube-backup ./cmd/backup

FROM alpine:3.24

# aws-cli backs the openkube-backup sidecar binary shipped below; running
# the sidecar from this image keeps it version-locked to the controller.
RUN apk add --no-cache ca-certificates aws-cli

COPY --from=builder /build/controller /usr/local/bin/controller
COPY --from=builder /build/openkube-backup /usr/local/bin/openkube-backup

USER 65532:65532

ENTRYPOINT ["controller"]
