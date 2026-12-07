---
name: SVAC / GB35114 sample, hardware or test vector offer
about: Share sanitized captures, a hardware loan window, or synthetic cert/key vectors
title: "[SVAC] "
labels: interop
assignees: ''
---

<!--
  Please keep this issue public-safe. Never post credentials, private keys,
  production certificates, internal hostnames/IPs, GB device IDs, personal
  data in video, or vendor-NDA material. For confidential material use
  GitHub private security reporting / the maintainer contact in README and
  leave only the sanitized probe report here.
-->

## What you can provide

- [ ] SVAC elementary stream / GB28181 `.ps` file
- [ ] pcap capture (`tcpdump -w`, classic pcap — not pcapng)
- [ ] Hardware loan / joint session window (SVAC 2.0 camera or H.264→SVAC gateway)
- [ ] Synthetic SM2 cert / VKEK / VEK test vectors + generation commands
- [ ] Code / test PR (library-first, failing test first, bilingual docs)

## Device / sample metadata

- Device model and firmware (generic, no serial numbers):
- SVAC version (1.0 / 2.0 / 3.0) and bit depth:
- GB35114 level claimed (A / B / C) and test report available: yes / no
- Video encryption: SM1 / SM4 / unknown
- Can the platform address be changed, and can test certificates be injected? yes / no / unknown

## Sanitized probe report (paste output, no pcap file attached)

```sh
gb28181 svac-probe -pcap tmp/capture.pcap
```

```text
paste `svac-probe` output here
```

## Checklist

- [ ] No real IPs, hostnames, SSIDs, credentials, keys or production certificates
- [ ] GB device/channel IDs replaced with `GB-DEVICE-1` / `GB-CHANNEL-1`
- [ ] No faces, licence plates or other personal data
- [ ] Sample data is licensed for test use, or kept private with metadata only

## What we will do

Confirm receipt, turn the sample into a golden test in this library (no version
number in the PR), and credit you in CHANGELOG/docs. We never claim GB 35114
compliance from a sample alone.
