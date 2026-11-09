#!/bin/bash

set -euo pipefail

sudo rm -rf out
mkdir -p out
docker build -t kernel kernel
docker run --rm -v $(pwd)/out:/out kernel

docker build -t u-boot u-boot
docker run --rm -v $(pwd)/out:/out u-boot
docker build -t blikvmd --build-arg VERSION="$(git describe --always --dirty)" --build-arg COMMIT="$(git rev-parse --short HEAD)" blikvmd
docker run --rm -v $(pwd)/out:/out blikvmd

./image/build.sh out
