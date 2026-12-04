# syntax=docker/dockerfile:1
# One image per binary (T12): `docker build --target ledger|core|gateway .`,
# each a static binary on distroless, run as nonroot. The target stack-init
# is for the Compose stack only (compose.yaml, profile "stack").
FROM golang:1.27 AS build
WORKDIR /src
COPY . .
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -o /out/ ./ledger/cmd/ledger ./core/cmd/core ./gateway/cmd/gateway ./devstack/cmd/stack-init \
    && mkdir /out/run

FROM gcr.io/distroless/static-debian12:nonroot AS ledger
COPY --from=build /out/ledger /ledger
ENTRYPOINT ["/ledger"]

FROM gcr.io/distroless/static-debian12:nonroot AS core
COPY --from=build /out/core /core
ENTRYPOINT ["/core"]

FROM gcr.io/distroless/static-debian12:nonroot AS gateway
COPY --from=build /out/gateway /gateway
ENTRYPOINT ["/gateway"]

# The three binaries and what sets the stack up with them. /run/cbs is the
# stack's volume: a new volume takes this directory's owner, so nonroot can
# write to it.
FROM gcr.io/distroless/static-debian12:nonroot AS stack-init
COPY --from=build /out/ledger /out/core /out/gateway /out/stack-init /
COPY --from=build --chown=nonroot:nonroot /out/run /run/cbs
ENTRYPOINT ["/stack-init"]
