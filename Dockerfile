FROM golang:1.25-alpine AS builder

WORKDIR /app
RUN apk add --no-cache git

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg
ENV CGO_ENABLED=0
RUN go build -mod=readonly -o /out/migrator ./cmd/migrator \
    && go build -mod=readonly -o /out/create_session ./cmd/create_session \
    && go build -mod=readonly -o /out/vk_auth ./cmd/vk_auth

FROM alpine:3.24

RUN apk add --no-cache ca-certificates ffmpeg font-dejavu libjpeg-turbo-utils=3.1.3-r0 lottieconverter tzdata
WORKDIR /root
COPY --from=builder /out/ ./

CMD ["./migrator"]
