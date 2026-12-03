ARG GOVERSION=1.27-alpine
FROM golang:$GOVERSION AS builder

WORKDIR /go/src
COPY . .

#ENV GOPROXY=https://goproxy.cn,direct
ENV CGO_ENABLED=0
RUN cd tide_server && rm -f tide_server && go build -trimpath -ldflags="-s -w" -o tide_server .

FROM alpine

VOLUME ["/var/tide_server"]
WORKDIR /var/tide_server

COPY --from=builder /go/src/tide_server/tide_server /bin/tide_server

CMD ["/bin/tide_server"]
