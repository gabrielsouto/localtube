# LocalTube in a container: one Go binary + Alpine's FFmpeg (with zscale/tonemap for HDR and libx264).
#
#   docker compose up -d --build
#
# Videos and the database live in the /data volume.

FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/localtube .

FROM alpine:3.24
RUN apk add --no-cache ffmpeg tzdata \
    && addgroup -S -g 1000 localtube && adduser -S -u 1000 -G localtube -h /data localtube \
    && mkdir -p /data && chown localtube:localtube /data
COPY --from=build /out/localtube /usr/local/bin/localtube
USER localtube
ENV LOCALTUBE_ADDR=:8090 \
    LOCALTUBE_DATA=/data
VOLUME /data
EXPOSE 8090 8443
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s \
    CMD wget -q -O /dev/null http://127.0.0.1:8090/manifest.webmanifest || exit 1
ENTRYPOINT ["localtube"]
CMD ["serve"]
