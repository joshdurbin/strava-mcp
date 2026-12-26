FROM golang:1.26-alpine AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/strava-mcp .

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /
COPY --from=build /out/strava-mcp /strava-mcp
COPY sql /sql

# Numeric: the kubelet cannot verify runAsNonRoot for a named user.
USER 65532:65532
ENTRYPOINT ["/strava-mcp"]
