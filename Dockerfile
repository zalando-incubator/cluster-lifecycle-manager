ARG BASE_IMAGE=gcr.io/distroless/static-debian12:latest
FROM ${BASE_IMAGE}
LABEL maintainer="Team Teapot @ Zalando SE <team-teapot@zalando.de>"

ARG TARGETARCH
COPY build/linux/${TARGETARCH}/clm /clm
COPY --from=ghcr.io/opentofu/opentofu:1.11.5@sha256:803659b85146edb23dfd55e60b4878971a98cde6c98494ee1630d00226945463 /usr/local/bin/tofu /usr/local/bin/tofu

CMD ["--help"]
ENTRYPOINT ["/clm"]
