# syntax=docker/dockerfile:1

FROM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/gcp-finops ./cmd/gcp-finops

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
WORKDIR /app
COPY --from=builder /out/gcp-finops /app/gcp-finops
COPY LICENSE THIRD_PARTY_NOTICES.md /app/
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/app/gcp-finops", "serve", "--addr", "0.0.0.0:8080"]
