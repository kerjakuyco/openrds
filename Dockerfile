FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
COPY web ./web
# The commit being built, which the console compares with newer ones, and its
# version's name, such as v0.2.0. install.sh sets both.
ARG OPENRDS_REVISION=""
ARG OPENRDS_VERSION=""
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.revision=${OPENRDS_REVISION} -X main.release=${OPENRDS_VERSION}" -o /out/openrds .

FROM alpine:3.22 AS disk-helper
# The label lets an update clear away old builds nothing uses.
LABEL org.opencontainers.image.source="https://github.com/kerjakuyco/openrds"
RUN apk add --no-cache util-linux e2fsprogs e2fsprogs-extra xfsprogs xfsprogs-extra rsync
# Set the mode explicitly: archives and Windows checkouts can drop the executable bit.
COPY --chmod=0755 disk-helper.sh /usr/local/bin/disk-helper
ENTRYPOINT ["/usr/local/bin/disk-helper"]

# Connection pooling for PostgreSQL. PgBouncer refuses to run as root.
FROM alpine:3.22 AS pooler
LABEL org.opencontainers.image.source="https://github.com/kerjakuyco/openrds"
RUN apk add --no-cache pgbouncer && adduser -D -H -u 1001 -s /sbin/nologin pgbouncer
USER pgbouncer
CMD ["pgbouncer", "/run/openrds/pgbouncer.ini"]

FROM docker:29-cli AS runtime
LABEL org.opencontainers.image.source="https://github.com/kerjakuyco/openrds" \
      org.opencontainers.image.licenses="Apache-2.0"
# Other servers are reached as Docker over SSH: the console makes its own key
# and reads a new server's host key before trusting it. Git checks for and
# downloads new versions of OpenRDS.
RUN apk add --no-cache openssh-keygen openssh-client-common git
WORKDIR /opt/openrds
COPY --from=build /out/openrds /usr/local/bin/openrds
COPY engines ./engines
COPY LICENSE NOTICE ./
ENV OPENRDS_DATA_DIR=/var/lib/openrds OPENRDS_LISTEN=0.0.0.0:8080
EXPOSE 8080
ENTRYPOINT ["openrds"]
