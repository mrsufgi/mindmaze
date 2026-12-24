# syntax=mirror.gcr.io/docker/dockerfile:1.27@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e
# The last stage is the server. `contract` runs the real claude-mem client and sync service against it.

FROM mirror.gcr.io/library/golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /mindmaze ./cmd/mindmaze

FROM mirror.gcr.io/oven/bun:1.4-debian@sha256:3dddea58e1f8f2240eca906b023fedb944f9a8352515a35309fd0c879fe00aaa AS bun

# claude-mem v17.19.0. Run this test before moving it: the calls it makes are not a public API.
FROM scratch AS claude-mem
ADD https://github.com/thedotmack/claude-mem.git#910300ea7a30b910b26d35b2550a5a978f214481 /

FROM bun AS sync
WORKDIR /sync
COPY --from=claude-mem /services/sync-api/package.json /services/sync-api/bun.lock ./
RUN bun install --frozen-lockfile --production --ignore-scripts
COPY --from=claude-mem /services/sync-api/src ./src

FROM bun AS client
WORKDIR /contract
COPY contract/package.json contract/bun.lock ./
RUN bun install --frozen-lockfile --ignore-scripts

FROM mirror.gcr.io/pgvector/pgvector:0.8.2-pg18 AS contract
ENV PGBIN=/usr/lib/postgresql/18/bin
RUN apt-get update && apt-get install -y --no-install-recommends curl && rm -rf /var/lib/apt/lists/*
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
COPY --from=sync /sync /opt/sync
WORKDIR /opt/contract
COPY --from=client /contract/node_modules ./node_modules
COPY --from=claude-mem /package.json ./claude-mem/
COPY --from=claude-mem /src ./claude-mem/src
COPY contract/ ./
COPY --from=build /mindmaze /usr/local/bin/mindmaze
CMD ["/opt/contract/contract.sh"]

FROM cgr.dev/chainguard/static:latest@sha256:9616212efb30553fb3426d2ce6dc82ff0c0199b209052683a76401331b654b80
COPY --from=build /mindmaze /mindmaze
ENTRYPOINT ["/mindmaze"]
CMD ["serve"]
