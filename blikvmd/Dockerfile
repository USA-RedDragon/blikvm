FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .

ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath \
    -ldflags "-s -w -buildid= -X main.version=${VERSION}" \
    -o /out/blikvmd . \
    && go version -m /out/blikvmd | head -n 3

FROM scratch AS rootfs

COPY --from=build /out/blikvmd /usr/sbin/blikvmd
COPY config.example.toml /etc/blikvmd/config.toml

FROM alpine

COPY --from=build /out/blikvmd /built/blikvmd
COPY config.example.toml /built/blikvmd.example.toml

ENTRYPOINT [ "sh", "-c", "exec cp -v /built/blikvmd /built/blikvmd.example.toml /out/" ]
