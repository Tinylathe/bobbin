#!/usr/bin/env python3
"""Stands in for yt-dlp in tests, so that nothing ever contacts YouTube.

A look-up is answered from a recorded-style JSON file. A download runs the real
yt-dlp on local media by swapping the URL for --load-info-json. The video id
chooses the scenario. This file is only for tests and is never part of Bobbin.
"""
import json
import os
import subprocess
import sys
import time

HERE = os.path.dirname(os.path.abspath(__file__))
REAL = os.environ["BOBBIN_SHIM_REAL"]
MEDIA = os.environ["BOBBIN_SHIM_MEDIA"]  # base URL of the local media server
LOG = os.environ.get("BOBBIN_SHIM_LOG")

# Messages in the form yt-dlp prints them, one per kind of failure.
LOOKUP_ERRORS = {
    "private0000": "Private video. Sign in if you've been granted access to this video. Use --cookies-from-browser or --cookies for the authentication",
    "removed0000": "Video unavailable. This video has been removed by the uploader",
    "agegate0000": "Sign in to confirm your age. This video may be inappropriate for some users. Use --cookies-from-browser",
    "members0000": "Join this channel to get access to members-only content like this video, and other exclusive perks.",
    "region00000": "Video unavailable. The uploader has not made this video available in your country",
    "upcoming000": "This live event will begin in 3 days.",
    "botcheck000": "Sign in to confirm you\u2019re not a bot. Use --cookies-from-browser or --cookies for the authentication.",
    "ratelimit00": "Unable to download API page: HTTP Error 429: Too Many Requests (caused by <HTTPError 429: Too Many Requests>)",
    "drmdrm00000": "This video is DRM protected",
    "network0000": "Unable to download API page: <urlopen error [Errno -3] Temporary failure in name resolution>",
    "outdated000": "Signature extraction failed: Some formats may be missing. Please report this issue on GitHub. Confirm you are on the latest version",
    "diskfull000": "unable to write data: [Errno 28] No space left on device: '/home/someone/.cache/bobbin/x.part'",
    "noruntime00": "Requested format is not available. Use --list-formats for a list of available formats",
    "mystery0000": "Something nobody has seen before",
}
WARNINGS = {
    "noruntime00": "[youtube] noruntime00: No supported JavaScript runtime could be found.",
}
DOWNLOAD_ERRORS = {
    "dlforbidden": "unable to download video data: HTTP Error 403: Forbidden",
    "dlnetwork00": "unable to download video data: <urlopen error [Errno 111] Connection refused>",
}



def become(command):
    """Hands over to another program. Windows has no exec that keeps the caller waiting."""
    if os.name == "nt":
        sys.exit(subprocess.run(command).returncode)
    os.execv(command[0], command)


args = sys.argv[1:]
if "--version" in args:
    become([REAL] + args)

url = args[args.index("--") + 1]
video = url.split("v=")[1]
lookup = "--dump-single-json" in args

if LOG:
    with open(LOG, "a") as f:
        f.write(json.dumps({"id": video, "lookup": lookup, "pid": os.getpid(), "args": args, "cwd": os.getcwd()}) + "\n")


def fail(message):
    if video in WARNINGS:
        print("WARNING: " + WARNINGS[video], file=sys.stderr)
    print(f"ERROR: [youtube] {video}: {message}", file=sys.stderr)
    sys.exit(1)


if video in LOOKUP_ERRORS:
    fail(LOOKUP_ERRORS[video])

with open(os.path.join(HERE, "info.json"), encoding="utf-8") as f:
    info = json.loads(f.read().replace("{media}", MEDIA))
info["id"] = video
if video == "hugevideo00":
    for fmt in info["formats"]:
        fmt["filesize"] = 9_000_000_000
if video in ("liesmall000", "slowliar000"):
    for fmt in info["formats"]:
        fmt["filesize"] = 1000  # the site promises a tiny file
if video == "toolong0000":
    info["duration"] = 36000
if video == "livestream0":
    info.update(is_live=True, live_status="is_live")
if video in ("plaintitle0", "slowplain00"):
    info["title"] = "How to turn a bobbin on a small lathe"
    info["channel"] = info["uploader"] = "Workshop Notes"
    info["duration"] = 754
if video == "longtitle00":
    info["title"] = ("A very long title that keeps going " * 6) + "Supercalifragilisticexpialidocious" * 3
    info["channel"] = "A channel with a name far too long to fit on one line of a small phone screen"

if lookup:
    if video == "qualitygone" and LOG and sum(json.loads(line).get("id") == video for line in open(LOG)) > 1:
        info["formats"] = [f for f in info["formats"] if f.get("height") != 720]  # 720p went away after the first look-up
    if video == "slowlookup0":
        time.sleep(30)
    print(json.dumps(info))
    sys.exit(0)

if video in DOWNLOAD_ERRORS:
    fail(DOWNLOAD_ERRORS[video])

path = os.path.join(os.getcwd(), "shim.info.json")
with open(path, "w", encoding="utf-8") as f:
    json.dump(info, f)

extra = []
if video.startswith("slow"):
    extra += ["--limit-rate", os.environ.get("BOBBIN_SHIM_RATE", "150K")]
if video == "slowconvert":
    # FFmpeg reads at playing speed, so converting takes as long as the clip.
    extra = ["--postprocessor-args", "ExtractAudio+ffmpeg_i:-re"]
if video == "joinslowly0":
    extra = ["--postprocessor-args", "Merger+ffmpeg_i1:-re"]
if video.startswith("slow"):
    # A grandchild that would outlive yt-dlp if only the direct child were stopped.
    helper = subprocess.Popen([sys.executable, "-c", "import time; time.sleep(90)"], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    if LOG:
        with open(LOG, "a") as f:
            f.write(json.dumps({"id": video, "helper": helper.pid}) + "\n")

cut = args.index("--")
if video == "slowliar000":
    # Without yt-dlp's own check, only Bobbin's watch on the folder can stop it.
    flag = args.index("--max-filesize")
    del args[flag : flag + 2]
    cut -= 2
become([REAL] + args[:cut] + extra + ["--load-info-json", path])
