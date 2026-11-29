# One image for every node; MODE/NODE_ID/PEERS (env) decide what it does.
# Built natively for the host arch (arm64 on an M-series Mac and on Fargate Graviton).
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY cmd ./cmd
COPY internal ./internal
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /kvnode ./cmd/kvnode

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /kvnode /kvnode
ENV PORT=8080
EXPOSE 8080
ENTRYPOINT ["/kvnode"]
