FROM golang:1.27.5-trixie AS build
RUN apt-get update && apt-get install -y --no-install-recommends libopus-dev libopusfile-dev libsoxr-dev libpulse-dev libpipewire-0.3-dev unzip libdigest-sha-perl pkg-config
WORKDIR /src
COPY scripts/native.sh scripts/
RUN sh scripts/native.sh
COPY go.mod go.sum ./
RUN go mod download
COPY bridge bridge
COPY third_party third_party
COPY cmd cmd
RUN cmp lib/ntgcalls.h third_party/ntgcalls/ntgcalls.h && go build -tags opus,soxr,with_opus_c -o bin/sip-tg-bridge ./cmd/sip-tg-bridge
RUN go test -tags opus,soxr,with_opus_c ./...
FROM debian:trixie-slim
RUN apt-get update && apt-get install -y --no-install-recommends libopus0 libopusfile0 libsoxr0 libpulse0 libpipewire-0.3-0t64 ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=build /src/lib/libntgcalls.so /usr/local/lib/
COPY --from=build /src/lib/LICENSE /src/lib/THIRD_PARTY_NOTICES.md /usr/share/doc/ntgcalls/
COPY --from=build /src/bin/sip-tg-bridge /usr/local/bin/
RUN ldconfig && mkdir /data && chown 10001:10001 /data
WORKDIR /data
USER 10001:10001
ENTRYPOINT ["sip-tg-bridge"]
CMD ["/data/config.yaml"]
