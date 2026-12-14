FROM golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS build
RUN apt-get update && apt-get install -y --no-install-recommends libssl-dev zlib1g-dev \
    && rm -rf /var/lib/apt/lists/*
ARG SQLCIPHER_REV=367f8d64f4252a7c1dd478a56ebe4b31c66b1867
RUN curl -fsSL "https://codeload.github.com/sqlcipher/sqlcipher/tar.gz/${SQLCIPHER_REV}" -o /tmp/sqlcipher.tgz \
    && echo 'caa05dc47d87800af28ae83c7185d4adbcb9406ec3f66b8e4c9110b6687a11ca  /tmp/sqlcipher.tgz' | sha256sum -c - \
    && mkdir /tmp/sqlcipher \
    && tar -xzf /tmp/sqlcipher.tgz -C /tmp/sqlcipher --strip-components=1 \
    && cd /tmp/sqlcipher \
    && CFLAGS="-O2 -DSQLITE_HAS_CODEC -DSQLITE_EXTRA_INIT=sqlcipher_extra_init -DSQLITE_EXTRA_INIT_MUTEXED=sqlcipher_extra_init -DSQLITE_EXTRA_SHUTDOWN=sqlcipher_extra_shutdown" LDFLAGS="-lcrypto" ./configure --disable-tcl --disable-readline --with-tempstore=yes --prefix=/opt/sqlcipher \
    && make -j2 install-dll install-headers
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go VERSION ./
COPY admin_assets ./admin_assets
ENV CGO_ENABLED=1 CGO_CFLAGS="-I/opt/sqlcipher/include" CGO_LDFLAGS="-L/opt/sqlcipher/lib" LD_LIBRARY_PATH="/opt/sqlcipher/lib"
RUN go test -tags libsqlite3 -mod=readonly ./... \
    && go build -tags libsqlite3 -mod=readonly -trimpath -ldflags="-s -w -X=main.appVersion=$(cat VERSION)" -o /out/whatssip . \
    && cp -L /opt/sqlcipher/lib/libsqlite3.so.0 /out/libsqlite3.so

FROM debian:bookworm-slim@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libssl3 zlib1g \
    && rm -rf /var/lib/apt/lists/* \
    && install -d -o 10001 -g 10001 -m 0700 /var/lib/whatssip /opt/whatssip/lib
COPY --from=build /out/libsqlite3.so /opt/whatssip/lib/
COPY --from=build /out/whatssip /usr/local/bin/whatssip
ENV LD_LIBRARY_PATH="/opt/whatssip/lib"
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/whatssip"]
