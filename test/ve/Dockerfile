FROM alpine:3.24.4 AS build
RUN apk add --no-cache gcc musl-dev linux-headers
WORKDIR /src
COPY ve-test.c .
COPY --from=uapi sun50i-ve.h /src/include/linux/sun50i-ve.h
RUN gcc -O2 -Wall -Wextra -static -Iinclude -o ve-test ve-test.c -lpthread

FROM scratch
COPY --from=build /src/ve-test /ve-test
