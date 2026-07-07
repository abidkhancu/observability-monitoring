FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download 2>/dev/null || true
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -o /agent ./cmd/agent

FROM gcr.io/distroless/static-debian12
COPY --from=build /agent /agent
COPY config.json.example /config.json
ENV CONFIG_PATH=/config.json
EXPOSE 8080
ENTRYPOINT ["/agent"]
