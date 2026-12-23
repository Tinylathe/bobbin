# Bobbin

Save a video you own, or have permission to download, as MP4 or MP3. Bobbin is a small
web page that runs on your own computer and uses [yt-dlp](https://github.com/yt-dlp/yt-dlp)
and [FFmpeg](https://ffmpeg.org) to do the work. It is made by
[Tinylathe](https://github.com/Tinylathe).

![Bobbin downloading a video: a preview on the left, and on the right a field of small squares a third full](docs/screenshot.png)

- Paste a link, see what it is, pick a format and quality, save the file.
- MP4 up to whatever the video has. H.264 with AAC where it exists, and a plain warning where it does not.
- MP3 with title, artist and cover picture.
- No ads, no accounts, no tracking. One program, free and open source.

## Before you use it

Use Bobbin for videos you made, or that you have clear permission to download.

YouTube's Terms of Service restrict downloading unless YouTube offers it, or YouTube and,
where it applies, the rights holder allow it. Owning a video does not by itself change
those terms; for your own uploads, YouTube Studio has a download button. You are
responsible for how you use Bobbin and for following the law where you live.

Bobbin does not sign in, does not use your browser's cookies, and does not get around copy
protection (DRM), age checks, region blocks or bot checks.

## Quick start

You need three programs next to Bobbin: yt-dlp, FFmpeg (with ffprobe) and a JavaScript
runtime, which yt-dlp needs for YouTube. [Deno](https://deno.com) is the recommended one;
Node 22 or newer also works.

### 1. Install what it needs

**Windows** (in Terminal or PowerShell). This one command also brings FFmpeg and Deno:

```
winget install yt-dlp.yt-dlp
```

**macOS**, with [Homebrew](https://brew.sh):

```
brew install yt-dlp ffmpeg deno
```

**Linux.** The yt-dlp in many distributions is too old, so install it with
[pipx](https://pipx.pypa.io). On Debian 12 or Ubuntu 24.04, or newer:

```
sudo apt install ffmpeg pipx curl unzip
pipx install "yt-dlp[default]"
pipx ensurepath
curl -fsSL https://deno.land/install.sh | sh
```

On macOS and Linux, **open a new terminal** afterwards, so that the new programs are found.

### 2. Get Bobbin

Download the file for your system from the
[releases page](https://github.com/Tinylathe/bobbin/releases) and unpack it.

| System | File name ends in |
| --- | --- |
| Windows | `windows_amd64.zip` |
| Mac with Apple silicon | `darwin_arm64.tar.gz` |
| Mac with Intel | `darwin_amd64.tar.gz` |
| Linux, ordinary PC | `linux_amd64.tar.gz` |
| Linux, ARM such as Raspberry Pi 64-bit | `linux_arm64.tar.gz` |

`SHA256SUMS` on the same page lists the checksum of each file.

The programs are not code-signed. Windows may say it protected your PC: choose **More
info**, then **Run anyway**. macOS may refuse to open it: run
`xattr -d com.apple.quarantine bobbin` in its folder first.

### 3. Run it

On Windows, double-click `bobbin.exe` in the unpacked folder. A black window opens, and
then the page in your browser. The first start can take a minute. Keep the black window
open while you use Bobbin, and close it to stop.

On macOS and Linux, run `./bobbin` in the unpacked folder and open
<http://127.0.0.1:8080>. Press Ctrl+C in the terminal to stop it.

If something is missing, the page and the terminal both say what.

## Docker

With this repository downloaded:

```
docker compose up --build -d
```

Then open <http://127.0.0.1:8080>. The image holds yt-dlp, FFmpeg and Deno. It runs as an
ordinary user with a read-only file system, and is published to your own computer only.
The log warns that it is listening beyond this computer; inside a container that is expected.

## Settings

Every setting is a flag and an environment variable. `bobbin --help` lists them.

| Flag | Environment variable | Default | What it does |
| --- | --- | --- | --- |
| `--listen` | `BOBBIN_LISTEN` | `127.0.0.1:8080` | Address and port to serve on |
| `--allow-host` | `BOBBIN_ALLOW_HOST` | none | Other names the page may be opened under, comma separated |
| `--yt-dlp` | `BOBBIN_YTDLP` | `yt-dlp` | Path to yt-dlp |
| `--ffmpeg` | `BOBBIN_FFMPEG` | `ffmpeg` | Path to FFmpeg; ffprobe must be in the same folder |
| `--js-runtime` | `BOBBIN_JS_RUNTIME` | `auto` | `deno`, `node`, `bun` or `quickjs`, optionally with `:path`, or `none` |
| `--dir` | `BOBBIN_DIR` | your cache folder | Where temporary files go. Two copies of Bobbin need a folder each |
| `--max-jobs` | `BOBBIN_MAX_JOBS` | `2` | Downloads running at once |
| `--max-queue` | `BOBBIN_MAX_QUEUE` | `5` | Downloads allowed to wait |
| `--max-length` | `BOBBIN_MAX_LENGTH` | `3h` | Longest video, `0` for no limit |
| `--max-size` | `BOBBIN_MAX_SIZE` | `4GB` | Largest download, `0` for no limit |
| `--min-free` | `BOBBIN_MIN_FREE` | `1GB` | Disk space to leave free |
| `--job-timeout` | `BOBBIN_JOB_TIMEOUT` | `1h` | Longest one download may take |
| `--keep` | `BOBBIN_KEEP` | `30m` | How long a finished file waits to be saved |
| `--keep-after-save` | `BOBBIN_KEEP_AFTER_SAVE` | `2m` | How long it stays after being saved |

## Keep yt-dlp up to date

YouTube changes often, and an old yt-dlp stops working. When downloads start failing,
update it first, then restart Bobbin.

| Installed with | Update with |
| --- | --- |
| winget | `winget upgrade yt-dlp.yt-dlp` |
| Homebrew | `brew upgrade yt-dlp deno` |
| pipx | `pipx upgrade yt-dlp` |
| Docker | Write `YTDLP_VERSION=<newest version>` in a file named `.env` next to `compose.yaml`, then `docker compose up --build -d` |

The newest version number is on the
[yt-dlp releases page](https://github.com/yt-dlp/yt-dlp/releases).

## Using it from elsewhere

Bobbin has no passwords of its own. If it is to be reached from anywhere but the computer
it runs on, put a web server with a password and HTTPS in front of it, and keep Bobbin
itself listening on `127.0.0.1`.

With [Caddy](https://caddyserver.com), make a password hash with `caddy hash-password`,
then use this `Caddyfile`:

```
bobbin.example.com {
	basic_auth {
		yourname PASTE-THE-HASH-HERE
	}
	reverse_proxy 127.0.0.1:8080
}
```

and start Bobbin with the same name:

```
bobbin --allow-host bobbin.example.com
```

With Docker, add `environment: ["BOBBIN_ALLOW_HOST=bobbin.example.com"]` to the service in
`compose.yaml`. With another web server, pass the original `Host` header through (in
nginx: `proxy_set_header Host $http_host;`), allow 2 minutes for an answer
(`proxy_read_timeout 120s;`) and do not buffer `/api/jobs/`.

**Do not run Bobbin as an open public service.** Anyone who found it could download
through your connection and fill your disk, you would be answerable for what they took,
and YouTube would be likely to block your address. One shared password is for you and
people you trust: there are no separate users.

## Privacy

- **What it contacts.** Only YouTube, through yt-dlp, and YouTube's picture servers, to
  fetch the preview image. Bobbin fetches that image itself, so your browser talks only to
  Bobbin. There is no telemetry and no update check.
- **What it keeps.** Temporary files in one folder, deleted shortly after you save them,
  after 30 minutes if you do not, and when Bobbin starts or stops. Look-up results are held
  in memory only, and are gone when Bobbin stops.
- **What it logs.** Start-up, warnings, and each download's random id with how it ended.
  No links or titles.
- **What stays with you.** Saved files carry the title, channel, description and video
  link in their tags. While a download is on screen, its random id is in the page address
  and so in your browser history.
- No cookies and no browser storage.

## Troubleshooting

| You see | Try |
| --- | --- |
| Bobbin cannot find yt-dlp or FFmpeg | Open a new terminal after installing. Or give the full path with `--yt-dlp` and `--ffmpeg` |
| yt-dlp could not read this video | Update yt-dlp and restart Bobbin |
| Bobbin cannot find a JavaScript runtime | Install Deno, or Node 22 or newer, and restart Bobbin |
| YouTube asked for proof that you are not a bot | Wait and try later, from a home connection. Servers in data centres are asked this often. Bobbin will not work around it |
| YouTube is refusing requests | Too many in a short time. Wait an hour or so |
| Bobbin does not answer to this host name | Start it with `--allow-host` and the name in your address bar |
| Cannot listen on 127.0.0.1:8080 | Another program has the port. Use `--listen 127.0.0.1:8090` |
| Not enough free disk space | Free some space, or lower `--min-free` |

**Details** under an error shows what yt-dlp reported.

## Limits

- YouTube only, one video at a time. No playlists or channels.
- No private, members-only, paid or age-restricted videos, and no live streams until they
  have ended and been processed.
- Above 1080p, YouTube usually offers only VP9 or AV1, which some players cannot open.
  Bobbin says so and does not re-encode.
- MP3 bit rates above the source's do not add quality.
- The estimated sizes are estimates.
- After a download has been saved or deleted, it has to be downloaded again.
- On macOS and Linux, if the Bobbin process is killed outright (not stopped with Ctrl+C), a
  download it was running may carry on by itself until it finishes.
- **How far it is tested.** The tests run on Linux and Windows with videos made for the
  purpose. It has also been tried by hand on a real YouTube video, but not yet on a Mac.
  Expect some rough edges in this first release, and please
  [open an issue](https://github.com/Tinylathe/bobbin/issues) when something breaks.

## Building from source

With [Go](https://go.dev) 1.25 or newer:

```
git clone https://github.com/Tinylathe/bobbin
cd bobbin
go build
```

The page is plain HTML, CSS and JavaScript in `web/`, built into the program. There are no
Go dependencies beyond the standard library.

To run the tests you also need FFmpeg, yt-dlp and Python 3. They use video made on the spot
and served from your own computer, and never contact YouTube.

```
go test ./...
```

The end-to-end tests are skipped if a program is missing; set `BOBBIN_E2E=required` to fail
instead. `node test/ui.mjs` walks the page in a browser with
[Playwright](https://playwright.dev) and saves screenshots.

## Licence and credits

Bobbin is MIT licensed, copyright Tinylathe. See [LICENSE](LICENSE).

- [yt-dlp](https://github.com/yt-dlp/yt-dlp), the Unlicense
- [FFmpeg](https://ffmpeg.org), LGPL or GPL depending on the build
- [Deno](https://deno.com), MIT
- [STIX Two Text](https://github.com/stipub/stixfonts), SIL Open Font License 1.1
  ([licence](web/OFL.txt))

Release downloads contain only Bobbin; you install the other programs yourself. The Docker
image you build includes them, each under its own licence.
