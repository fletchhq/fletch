# The Fletch TechEmpower entry as a static binary. The suite builds against
# this checkout's modules, so build from the repository root:
#
#   docker build -f bench/techempower/Dockerfile -t fletch-tfb .
#   docker run --rm -p 8080:8080 -e TFB_DSN=postgres://... fletch-tfb
FROM golang:1.27 AS build
ARG GOAMD64=v3
ENV GOWORK=off CGO_ENABLED=0 GOAMD64=${GOAMD64}
WORKDIR /src
COPY . .
WORKDIR /src/bench/techempower
RUN go build -trimpath -ldflags="-s -w" -o /out/fletchapp ./cmd/fletchapp

FROM scratch
COPY --from=build /out/fletchapp /fletchapp
ENV TFB_DSN=postgres://benchmarkdbuser:benchmarkdbpass@tfb-database:5432/hello_world?sslmode=disable
EXPOSE 8080
ENTRYPOINT ["/fletchapp", "-addr", ":8080"]
