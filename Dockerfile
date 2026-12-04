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
    && go build -mod=readonly -o /out/vk_auth ./cmd/vk_auth \
    && go build -mod=readonly -o /out/vk_audio_probe ./cmd/vk_audio_probe \
    && go build -mod=readonly -o /out/vk_poll_probe ./cmd/vk_poll_probe

FROM alpine:latest

RUN apk add --no-cache ca-certificates ffmpeg font-dejavu lottieconverter tzdata
WORKDIR /root
COPY --from=builder /out/ ./

CMD ["./migrator"]
