# syntax=mirror.gcr.io/docker/dockerfile:1.27@sha256:4edf897a3ffa55b89f906fc8cc78afdb3f1834cc9c7083565e611a8a7d5fe99e
# The last stage is the server. `contract` runs the real claude-mem client and sync service against it.

FROM mirror.gcr.io/library/golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN go build -trimpath -ldflags='-s -w' -o /mindmaze ./cmd/mindmaze

FROM scratch AS onnxruntime
ADD --unpack --checksum=sha256:cc5c72baf5ae5c8238a6841f0897227be2d02826b9cf98eaf02fdefaeeb03a57 https://github.com/microsoft/onnxruntime/releases/download/v1.31.0/onnxruntime-linux-x64-1.31.0.tgz /

# What MODEL_DIR needs: bge-small-en-v1.5 in 8 bits, its vocabulary and the library that runs it, for x86-64.
FROM scratch AS model
COPY --from=onnxruntime /onnxruntime-linux-x64-1.31.0/lib/libonnxruntime.so.1.31.0 /libonnxruntime.so
ADD --checksum=sha256:6c9c6101a956d62dfb5e7190c538226c0c5bb9cb27b651234b6df063ee7dbfe4 https://huggingface.co/Xenova/bge-small-en-v1.5/resolve/ea104dacec62c0de699686887e3f920caeb4f3e3/onnx/model_quantized.onnx /model.onnx
ADD --checksum=sha256:d241a60d5e8f04cc1b2b3e9ef7a4921b27bf526d9f6050ab90f9267a1f9e5c66 https://huggingface.co/Xenova/bge-small-en-v1.5/resolve/ea104dacec62c0de699686887e3f920caeb4f3e3/tokenizer.json /tokenizer.json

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

FROM mirror.gcr.io/pgvector/pgvector:0.8.2-pg18@sha256:42e7f6b4e1eceb02ff14e3e6bc6108bbe259abbe83879dc1845d0da1ddeb555d AS contract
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
COPY --from=model --chmod=755 / /model
ENV MODEL_DIR=/model
CMD ["/opt/contract/contract.sh"]

FROM cgr.dev/chainguard/glibc-dynamic:latest@sha256:8d154854285799e1f29d173513103a977f92d5445dd67477cda6d81c63f6042d
COPY --from=build /mindmaze /mindmaze
COPY --from=model --chmod=755 / /model
ENV MODEL_DIR=/model
ENTRYPOINT ["/mindmaze"]
CMD ["serve"]
