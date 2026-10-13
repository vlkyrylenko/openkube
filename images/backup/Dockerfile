# openkube-backup — standalone S3 backup/restore app for opencode workspace
# data volumes (logic in internal/backup, CLI in cmd/backup).
#
# Its own image and release cadence: sizing, tags and scheduling are the
# deployment's (Helm) concern; the controller only references the image via
# BACKUP_IMAGE. Built by .github/workflows/build-backup.yml.
FROM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./
RUN go mod download

# cmd/backup depends only on internal/backup (stdlib otherwise), so a
# minimal context keeps this image's cache independent from controller churn.
COPY cmd/backup ./cmd/backup
COPY internal/backup ./internal/backup
RUN CGO_ENABLED=0 GOOS=linux go build -o openkube-backup ./cmd/backup

FROM alpine:3.24

# The app execs the aws CLI directly (argv, no shell wrapper); alpine ships
# aws-cli v2 in community.
RUN apk add --no-cache ca-certificates aws-cli

COPY --from=builder /build/openkube-backup /usr/local/bin/openkube-backup

USER 65532:65532

ENTRYPOINT ["/usr/local/bin/openkube-backup"]
CMD ["sync"]
