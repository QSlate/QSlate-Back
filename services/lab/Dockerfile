FROM golang:1.26-alpine AS build
WORKDIR /src
ENV GOWORK=off
COPY go.* ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags='-s -w' -o /out/service ./cmd/service
RUN CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags='-s -w' -o /out/worker ./cmd/worker

# kubectl for the Kubernetes backend (execution.backend = "kubernetes"), same minor
# version as the cluster, checked against the official checksums.
FROM alpine:3.23 AS kubectl
ARG TARGETARCH
ARG KUBECTL_VERSION=v1.36.5
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) sum=33bc88a24c3b09cf55bfd59e6ca977881b61fc3f25ab65bc80c65b430248648e ;; \
      arm64) sum=88fc1aca8fd0c1b44fe379f67c39bd6858bdfc50241dc55775f84d0f5b31da3a ;; \
      *) echo "unsupported architecture $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    wget -qO /kubectl "https://dl.k8s.io/release/${KUBECTL_VERSION}/bin/linux/${TARGETARCH}/kubectl"; \
    echo "$sum  /kubectl" | sha256sum -c -; \
    chmod 0755 /kubectl

FROM alpine:3.23 AS worker
COPY --from=kubectl /kubectl /usr/local/bin/kubectl
RUN apk add --no-cache ca-certificates docker-cli && addgroup -S -g 10001 qslate && adduser -S -D -H -u 10001 -G qslate qslate
WORKDIR /app
COPY --from=build /out/worker /app/worker
COPY config/lab.json /app/config/lab.json
USER 10001:10001
ENTRYPOINT ["/app/worker"]

# Default build is the API; the privileged worker is an explicit target.
FROM alpine:3.23 AS api
RUN apk add --no-cache ca-certificates && addgroup -S -g 10001 qslate && adduser -S -D -H -u 10001 -G qslate qslate
WORKDIR /app
COPY --from=build /out/service /app/service
COPY config/lab.json /app/config/lab.json
USER 10001:10001
EXPOSE 8080
ENV HTTP_ADDR=:8080
ENTRYPOINT ["/app/service"]
