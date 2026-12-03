FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations
RUN CGO_ENABLED=0 go build -trimpath -o /warehouse ./cmd/warehouse

FROM alpine:3.20
COPY --from=build /warehouse /usr/local/bin/warehouse
USER nobody
ENTRYPOINT ["warehouse"]
