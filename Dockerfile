FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd cmd
COPY internal internal
ARG VERSION=dev
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /ledgerforge ./cmd/ledgerforge

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=build /ledgerforge /ledgerforge
USER 65532:65532
EXPOSE 8420
ENTRYPOINT ["/ledgerforge"]
CMD ["serve"]
