# Builds FitGuard from source. The published image uses Dockerfile.release.
# Keep this Go version in step with go.mod, or the image can behave
# differently from what CI tested.
FROM golang:1.26-alpine AS build
WORKDIR /src

# Dependencies first, so a source edit does not download them all again.
COPY go.mod go.sum ./
RUN go mod download
COPY . .

# A static binary needs no libc, so the final image can be empty (scratch).
# -s -w drops debug symbols to make it smaller.
RUN CGO_ENABLED=0 go build -ldflags "-s -w" -o /fitguard ./cmd/fitguard

FROM scratch
# scratch has no CA certificates. Without them every provider call fails
# with "x509: certificate signed by unknown authority".
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /fitguard /fitguard
# data_dir defaults to the working directory, so this puts fitguard.db in
# /data next to the config. Without it the database lands in / and is lost
# when the container is replaced, even with a volume on /data.
WORKDIR /data
EXPOSE 8787
# CMD holds default arguments only, so `docker run fitguard init` (or any
# other command) still works.
ENTRYPOINT ["/fitguard"]
CMD ["run", "--config", "/data/config.yaml"]
