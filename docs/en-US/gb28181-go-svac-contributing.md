# SVAC / GB 35114 interop: what we need and how to help

This library implements GB 35114 levels A/B/C in a **software form** over
PS-on-RTP (per-AU SM2/SM3 signatures at B, SM4-OFB payload encryption under a
VKEK-sealed VEK at C, negotiated in the INVITE SDP). See the
[GB35114 manual](gb28181-go-gb35114.md) for the wire format. SVAC (GB/T
25724) video/audio travels through `psmux` as an **opaque access unit**
(video stream type `0x80`, audio `0x9B`) — we can carry and demux it, but we
do not decode it.

**This is not a GB 35114 certified product.** The signature/key carriage in
the software form is documented by this library; commercial SVAC cameras put
those fields in the SVAC bitstream. Native SVAC B/C interop therefore needs
real samples and a test window — that is what this page asks for.

## What helps us most

1. **Sample streams / captures** — SVAC elementary streams, GB28181 `.ps`
   files, or pcap. A *plain* stream plus a *signed/encrypted* one of the same
   scene is ideal, together with the SDP that negotiated the session.
2. **Hardware loan / joint session** — an SVAC 2.0 (GB/T 25724-2017) camera
   or an H.264→SVAC transcoder/gateway rated GB35114 B/C, which can be
   pointed at a test platform of our own and accepts test certificates.
   Tell us the model, firmware, whether it uses SM1 or SM4 for video
   encryption, and whether certificates can be injected.
3. **Certificate / key test vectors** — **synthetic-only** SM2 device and
   platform certificates, VKEK/VEK samples, and the commands used to
   generate them (e.g. GmSSL). Never send production keys.
4. **Code and tests** — protocol-layer PRs in this repository: failing test
   first, implementation second, CI green, bilingual docs, no version
   numbers in the PR (releases are a separate decision).

## Sanitize before you send anything

Use the new `svac-probe` subcommand; it prints **only metadata** — RTP flows,
codec detection (including SVAC stream types), timestamp continuity and SDP
security markers — and **no addresses, payload bytes, certificates, keys or
device IDs**. Paste that output into an issue:

```sh
tcpdump -i eth0 -s 0 -w tmp/capture.pcap 'udp host <platform>'
gb28181 svac-probe -pcap tmp/capture.pcap
gb28181 svac-probe -pcap tmp/capture.pcap -json
```

Classic pcap only (`tcpdump -w`); pcapng is rejected on purpose. Keep the
pcap itself in `tmp/` — this repository's hygiene gate rejects capture files.

Remove or replace before sharing:

- real IP addresses, hostnames, Wi-Fi SSIDs and ports that map your network;
- GB device/channel IDs (use `GB-DEVICE-1` / `GB-CHANNEL-1` placeholders);
- credentials, private keys, tokens, certificates issued for production;
- faces, licence plates or other personal data in sample video;
- vendor NDA material and anything subject to an internal confidentiality
  rule.

Public issues must stay public-safe. For confidential material use GitHub's
private security reporting or the maintainer contact listed in the README;
send only the probe report in the public issue. Sample data must be free to
use for testing; otherwise keep it private and let us work from the metadata.

Open an issue with the **"SVAC / GB35114 sample, hardware or test vector
offer"** template, or reply to an existing interop issue. Contributors are
credited in CHANGELOG/docs; no version bump is needed for an interop vector.

## References we studied (no code was copied from them)

| Project | What it gave us |
|---|---|
| [GmSSL](https://github.com/guanzhi/GmSSL) (Apache-2.0) | SM2/SM3/SM4, certificates, SM2 envelopes; a vector generator and interop oracle |
| [NanGBD-Android](https://github.com/nanguantong/NanGBD-Android) (Apache-2.0) | GB 35114 A-level device-side flow and control signalling; B/C is still a TODO there |
| [ZLMediaKit](https://github.com/ZLMediaKit/ZLMediaKit) | SVAC pass-through in PS/RTP (its decoder is closed source) |
| [libsvac3d](https://github.com/OpenIPC/libsvac3d) | SVAC 3 draft decoder (based on uavs3d) — bitstream syntax reference only, not a B/C implementation |
| SVAC Alliance reference code / decoder SDK | Member-only, free, with IP commitments — **not** redistributable in a public repo |

The architecture rule stays the same: wire formats land in this library
with golden tests first, then product pins move. SVAC-native parsing will be
added incrementally and documented as **experimental interop**, never as a
compliance claim.
