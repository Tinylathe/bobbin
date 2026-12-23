# Changelog

## 1.1.0

- On Windows, Bobbin sets itself up: it downloads yt-dlp, FFmpeg and Deno from their own
  projects the first time it starts, checks them, and gets the newest yt-dlp at each start.
  No more commands to paste.
- The Windows download is one file, `Bobbin.exe`.
- The page opens at once and shows how far the set-up is.
- Double-clicking Bobbin a second time opens the page of the one that is running, and a port
  taken by another program no longer stops it.
- The size next to an MP4 quality is right. It could be more than three times too high,
  which could also refuse a long video as too large. Where YouTube gives no size, the page
  says so.
- QuickJS-NG is accepted as a JavaScript runtime.

## 1.0.0

The first release.

- Save a YouTube video you own or may download as MP4 or MP3.
- Preview with title, channel, length and picture before downloading.
- MP4 at the heights the video has, with H.264 and AAC where they exist. No re-encoding.
- MP3 at 128, 192, 320 kbps or best, with title, artist and cover.
- Live progress, cancel, a queue, and files that delete themselves.
- One program for Windows, macOS and Linux, and a Docker setup.
