FROM alpine:3.24
RUN apk add --no-cache ca-certificates && addgroup -g 65532 infrakube && adduser -D -u 65532 -G infrakube infrakube
COPY --from=hashicorp/terraform:1.17.3 /bin/terraform /usr/local/bin/terraform
COPY --from=ghcr.io/opentofu/opentofu:1.13.11 /usr/local/bin/tofu /usr/local/bin/tofu
COPY bin/infrakube-platform-linux /usr/local/bin/infrakube-platform
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/infrakube-platform"]
