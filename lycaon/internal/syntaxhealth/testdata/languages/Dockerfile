# syntax=docker/dockerfile:1
ARG VERSION=1.27
FROM --platform=linux/amd64 golang:${VERSION}-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS="-mod=readonly"
COPY go.mod go.sum ./
RUN apk add --no-cache git \
    && if [ "$VERSION" = "1.27" ]; then echo new; else echo old; fi \
    && go mod download
COPY --chown=1000:1000 . .
RUN for name in a b; do echo "$name"; done; go build -o /out/app ./cmd/app
FROM scratch
LABEL org.example.name="app" org.example.version="1"
COPY --from=build /out/app /app
EXPOSE 8080/tcp
USER 1000
HEALTHCHECK --interval=30s CMD ["/app", "health"]
ENTRYPOINT ["/app"]
CMD ["serve", "--port", "8080"]
