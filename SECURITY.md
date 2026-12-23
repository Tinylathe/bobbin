# Security

## Reporting a problem

Please report security problems privately through GitHub:
[Report a vulnerability](https://github.com/Tinylathe/bobbin/security/advisories/new).
Do not open a public issue for them.

Say what you did, what happened and which version you run (`bobbin --version`).
Leave out links to private or unlisted videos.

## What Bobbin is built to withstand

Bobbin is meant for one person on their own computer. By default it listens only there,
checks the Host and Origin of requests, and passes yt-dlp nothing from a link except the
video id.

It has no accounts. Anyone who can reach it can use it, so do not put it on a network or
the internet without a password in front of it.

Problems in yt-dlp, FFmpeg or Deno belong to those projects.
