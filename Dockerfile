# syntax=docker/dockerfile:1.7
# Сборка: docker build --build-arg VERSION=v1.0.0 -t regpanel .

ARG GO_VERSION=1.24

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=""
ARG DATE=""
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath \
      -ldflags "-s -w \
        -X github.com/alekseybb197/regpanel/internal/version.Version=${VERSION} \
        -X github.com/alekseybb197/regpanel/internal/version.Commit=${COMMIT} \
        -X github.com/alekseybb197/regpanel/internal/version.Date=${DATE}" \
      -o /out/regpanel ./cmd/regpanel

# distroless/static: без shell и пакетного менеджера, пользователь nonroot (65532).
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/regpanel /usr/local/bin/regpanel
# В контейнере слушаем все интерфейсы — доступ ограничивается публикацией портов
# и/или basic auth в конфигурации.
ENV REGPANEL_CONFIG=/etc/regpanel
EXPOSE 8080
USER 65532:65532
HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
  CMD ["/usr/local/bin/regpanel", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/regpanel"]
CMD ["serve"]
