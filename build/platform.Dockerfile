FROM hashicorp/terraform:1.17.3 AS terraform
FROM golang:1.27.4-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY pkg ./pkg
COPY cmd ./cmd
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -o /infrakube-platform ./cmd/platform
FROM alpine:3.24
RUN apk add --no-cache ca-certificates && addgroup -g 65532 infrakube && adduser -D -u 65532 -G infrakube infrakube
COPY --from=terraform /bin/terraform /usr/local/bin/terraform
COPY --from=ghcr.io/opentofu/opentofu:1.13.11 /usr/local/bin/tofu /usr/local/bin/tofu
COPY --from=builder /infrakube-platform /usr/local/bin/infrakube-platform
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/infrakube-platform"]
