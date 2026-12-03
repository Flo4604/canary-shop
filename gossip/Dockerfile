FROM golang:1.25.10-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go index.html ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /gossip .

FROM alpine:3.23
RUN addgroup -g 10001 demo && adduser -D -u 10001 -G demo demo
COPY --from=build /gossip /usr/local/bin/gossip
USER 10001:10001
EXPOSE 8080 7946/udp
ENTRYPOINT ["gossip"]
