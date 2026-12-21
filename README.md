# SIP ↔ Telegram voice bridge

A Go gateway for a dedicated Telegram user account and a SIP provider or PBX. It handles one private conversation per instance. Use a separate account, session, working directory, SIP port and RTP range per independent line that must carry concurrent calls. Multiple registered trunks on one instance share one call slot.

## Quick start on Linux

Use Docker Compose with host networking. For a domestic-only provider and a Telegram host in a different country see [the two-host guide](deploy/README.md). For a PBX on the same host start with config.yaml. These are sample files, never put credentials in the tracked copies.

    mkdir -p data
    cp config.yaml data/config.yaml
    $EDITOR data/config.yaml
    sudo chown -R 10001:10001 data
    sudo chmod 700 data
    docker compose build
    docker compose run --rm bridge /data/config.yaml --check
    docker compose run --rm bridge

Use the gateway account's Telegram API ID and hash from https://my.telegram.org and the numeric owner ID of a different Telegram user. Complete the interactive login, including 2FA if applicable. Send a private message to the gateway from the owner to populate its peer cache. Check /status. Stop the foreground instance before starting the daemon.

    docker compose up -d
    docker compose logs --tail 80 bridge

The check mode parses YAML, validates supported settings, loads NTgCalls and lists codecs without contacting Telegram or SIP. It does not check credentials, network reachability or audio. Do not copy session files between running instances. Restrict access to data and logs, which may contain caller IDs. Back up persistent data privately.

## Calls and control

- SIP INVITE rings the configured owner or a numeric Telegram ID chosen by the exact SIP To user in sip_routes. Unmatched calls go to the owner. The bridge sends ringing first and answers after Telegram media connects.
- /call +12025550123 [line] calls the owner on Telegram first and only then dials SIP. Use /call 101 with the local echo route before enabling paid calls. Early media on outbound SIP is enabled by default. The setup timeout covers both legs together.
- An ordinary Telegram call to the gateway is declined unless its caller appears in inbound_routes or telegram_aliases. For example, set inbound_routes to {123456789: "101"}. This accepts the Telegram leg before dialing the fixed extension on the default SIP line. The SIP INVITE includes X-TG-User-ID. Prefer numeric IDs for any route that can incur charges. Optional aliases resolve once at startup and can change ownership. Resolution failures stop startup. There is no public catch-all.
- /hangup cancels setup or ends the active call. /dtmf 12*# sends negotiated 8 kHz telephone events. Avoid sending sensitive codes in chat. /history shows the latest 20 calls in memory, including missed calls. /redial uses the last manually dialed number and currently selected line. /lines lists lines and /line office selects one. Selection and history reset at restart.
- /status reports registration, duration, RTP packet count, sequence gaps, queue depth, silent playback ticks and received tone count. Queue depth is a local latency estimate. Gaps can include reordering and are not an end-to-end loss measurement.
- Only the configured owner can issue commands in private chat. Optionally export BRIDGE_BOT_TOKEN before starting Compose and privately send /start to that bot. It provides call-specific keypad and hangup buttons. The gateway user account still handles all voice. The bot uses an in-memory login. No Telegram Web session is involved.

## SIP settings and migration

The default listener now binds loopback and uses only the configured transport. For a remote PBX set bind_host to a local interface IP and list its signaling source under trusted_sip_hosts: IPs, or domains that are re-resolved when their DNS TTL expires, no more often than every 20s, so a provider that moves servers by DNS keeps working; when a domain changes address the bridge re-registers at once. Rejected sources are logged. When present this list replaces inbound digest authentication. Use a private link and firewall. With an empty list and configured credentials, incoming requests must pass digest authentication using the default credentials. Some carriers do not answer inbound challenges. Use the carrier's documented signaling IPs or terminate the trunk on a PBX. Configure external_ip if the advertised SIP and SDP IP differs. For a registered trunk provide both auth_user and auth_password. Static peers require neither. Additional lines share the listener and transport. Registration retries use bounded exponential backoff and report offline/recovery transitions.

The SIP audio period is 20 ms. Telegram uses 48 kHz mono in 10 ms blocks. Opus negotiates a two-channel SDP mapping with mono PCM. PCMA, PCMU and G.722 are available. jitter.min_packets is a compatibility switch (zero disables the LiveKit jitter stage, positive enables it). The example opens a bounded RTP/RTCP range. The legacy zero call limit now means one. Larger values fail validation. Unknown YAML fields are rejected.

## Native builds and verification

Use Go 1.27.5, CGO, curl, unzip, shasum and pkg-config. On macOS ARM64 install opus, opusfile and libsoxr with Homebrew. On Debian use the development packages in Dockerfile. Run make check to download the matching SHA-256 verified NTgCalls archive, check the header, run race tests, build, vet and verify modules. Keep lib beside the build tree. Linux x86-64 and ARM64 use glibc. Docker is the portable deployment path.

    make check
    bin/sip-tg-bridge config.yaml --check
    go test -race -tags opus,soxr,with_opus_c -run TestLoopback -count=100 ./bridge

The loopback test uses two real local Diago endpoints, audio RTP, a telephone event and BYE. It does not use a paid trunk. The NTgCalls smoke test creates a native call and installs its capture source without a Telegram login. Check both directions with your real accounts before relying on this gateway. Test 183 ringback, simultaneous attempts, packet loss, caller cancellation during setup, remote hangup, a long conversation and re-registration after an outage. Confirm the PBX releases each channel.

## Dependencies and provenance

Diago and sipgo are upstream Go modules. LiveKit media-sdk supplies codecs, resampling and jitter handling. Pion ICE 4.4.1 and TURN 5.0.12 are pinned via go.mod because Diago 0.42.2 uses STUN v3 and compatible transport interfaces. Remove both overrides together when the upstream APIs align and rerun the tests. The native adapter under third_party/ntgcalls is based on pytgcalls/ntgcalls v3.0.7 examples/go/ntgcalls at 6cbf3c5404e00f72dcefb85c6b8fb856f7078557 with local linkage and ordered frame and signaling callbacks. The C header matches the release. Preserve its LGPL license and the upstream archive's notices. The old local Diago copy, legacy group-call helpers, custom resolver shim and native source submodule are no longer used.
