# mdown

[mdown.cc](https://mdown.cc) is a free media downloader: paste a link, pick video or audio, keep
the file. No ads, no account, no tracking. The page is plain HTML, CSS and JavaScript with no
build step and no dependencies. The work happens on a small Python 3 API that this repo also
contains: stdlib http server, yt-dlp and ffmpeg, speaking the cobalt v11 request shape. Both
halves are MIT licensed, with one vendored exception noted at the end. The page is static and
hosted on GitHub Pages; the API is one process on one VPS, because a browser cannot fetch video
from most sites by itself. There is nothing to buy and nothing to sign up for; the running costs
are covered by optional tips.

## the go-rewrite branch

This branch replaces both halves:

- `api/` is the API in **Go** (standard library plus `golang.org/x/net`). Same routes, same
  `MDOWN_*` environment, same cobalt v11 shapes as the Python API in `server/`. The tunnel
  now **streams**: a single source is relayed with parallel ranged requests (exact length,
  resumable), and split video and audio are muxed by ffmpeg into the response as they arrive.
  A download starts in about two seconds instead of waiting for the whole file on the server.
  Jobs that cannot stream (DASH fragment lists, cover art in ogg) still go through yt-dlp and
  the disk, as before.
- `web/` is the page in **React + TypeScript**, bundled by **Bun**. It ships with Preact's
  React-compatible runtime (about 41 KB of gzipped JavaScript on first load);
  `MDOWN_REACT=1 bun run build` ships real React instead. The local tools, the settings sheet,
  the donate page and the service logos load only when they are used.

```sh
cd api && go test ./...                 # API tests
cd web && bun install && bun run build  # site -> web/dist
api/deploy/deploy.sh <vps-ip> stage     # run beside the live API on :9100
api/deploy/deploy.sh <vps-ip> smoke     # real downloads against it
api/deploy/deploy.sh <vps-ip> switch    # make it live (rollback: ... rollback)
```

The same tests run in a container, which is what CI builds:

```sh
docker build -f api/Dockerfile --target test -t mdown-api-test .   # vet + race + suite
docker build -f api/Dockerfile -t mdown-api .                     # the runtime image
docker run --rm -p 9000:9000 mdown-api                            # serve it locally
```

What protects what is set out in DEPLOY.md under "Security notes".

The rest of this file describes the original Python and plain-JavaScript version.

## run it

```sh
git clone https://github.com/kelllar/mdown
cd mdown
python3 -m http.server 4331     # then open http://127.0.0.1:4331/
```

There is nothing to install and nothing to compile. Any static file server will do.

A fresh clone points at `https://api.mdown.cc`. `DEFAULT_INSTANCE` at the top of
`assets/app.js`. That instance only accepts requests from `https://mdown.cc`, so locally the page
loads and nothing downloads. Run your own API with
`MDOWN_CORS_ORIGINS=http://127.0.0.1:4331`, or open settings (⌘K, ctrl-K elsewhere, or the gear
in the header), go to **Server**, paste an instance you may use, and press **Check**. A green pill
in the header means it answered.

Change `DEFAULT_INSTANCE` before you publish a fork, or leave it empty and every visitor starts
with no server connected.

## self-host the api

`server/` is the API. One Python process, standard library only, shelling out to `yt-dlp` and
`ffmpeg`. It is written for Ubuntu 22.04 or 24.04 on 1 vCPU and 1 GB of RAM: no Docker, no
database, no GPU. For a 1 GB box set `MDOWN_MAX_CONCURRENT=1`.

From this repo, on a machine that can SSH to the VM:

```sh
bash server/deploy/deploy-to.sh <vps-ip> root
```

That copies `server/`, installs the packages, creates the `mdown` user and a venv, writes
`/etc/mdown/api.env`, installs the systemd units and Caddy, and gets a certificate. Re-running it
is the update path. `server/deploy/install.sh` does the same work if you would rather be on the
box.

The script is written for this deployment, so two things are hard-coded for `mdown.cc`:

- `server/deploy/Caddyfile` is the site block for `api.mdown.cc`. Change the domain or Caddy
  will ask Let's Encrypt for a certificate it cannot get.
- `install.sh` defaults `API_DOMAIN=api.mdown.cc` and `SITE_ORIGIN=https://mdown.cc`, and the
  second one becomes `MDOWN_CORS_ORIGINS`. Set both in the environment when you run it.

Everything else is a knob in `/etc/mdown/api.env` and `server/mdown_api/config.py` documents each
one. The defaults are ceilings for a small box, not targets: **8K** (`MDOWN_MAX_HEIGHT=4320`),
**30 minutes** (`MDOWN_MAX_DURATION=1800`), **2 GB** per file (`MDOWN_MAX_OUTPUT_MB=2048`),
**2 downloads at once and 6 waiting**, **500 jobs per day**, and per-address rate limits
(30 requests a minute, 60 downloads per 5 minutes). A finished file is deleted 60 seconds after
it is handed over, or after 15 minutes if nobody fetches it.

An API key (`MDOWN_API_KEY`) and a Cloudflare Turnstile check (`MDOWN_TURNSTILE_SITEKEY` plus
`MDOWN_TURNSTILE_SECRET`) are both optional and both off by default. With the key unset the API
is open to any client whose origin is listed in `MDOWN_CORS_ORIGINS`, which is the right shape
for a personal instance.

## what it does not do

- **no drm.** netflix, spotify, disney+, prime video, audible: the media is encrypted on purpose
  and the request fails. the error says so. there is no attempt to work around it.
- **no logins.** no account here means nothing behind a sign-in: private videos, member-only
  posts, subscriber streams, most age-gated content. a server operator can add their own
  `cookies.txt` for a source that needs one; the public instance does not ship one.
- **no paywalls, no region locks.** rented and subscribed content is out, and so is pretending
  to be in another country.
- **no piracy.** it does not host, index, mirror or share anything. one link becomes one file for
  one person, from that person's own request, and the file is deleted afterwards. there is no
  library and no way to hand a download to somebody else.
- **no OCR.** image-based subtitles (PGS, VobSub) are detected and named, not converted to text.
- **no watermark removal.** tags in the container can be stripped; pixels cannot.

what you download, and whether you may, is yours to weigh. the terms page says it at length.

## privacy

the server is built so the person running it cannot see what anyone downloaded.

- no database, no download history, no per-user record. there is nothing to look up later.
- the api log keeps the method, the route and the status. a tunnel path is written
  `/tunnel/[redacted]`, query strings are dropped, and a link that a toolchain prints is
  replaced with `[url]`. no address, no user agent, no referer, no cookie.
- caddy's access log drops the uri, the client address, and every request and response
  header. no browser, no language, no referer, no cookies, and no file name from a
  `Content-Disposition`. it keeps the method, the status, the size and how long it took.
- the link lives in memory while a job runs. it is never written to a log or a database.
- a finished file sits in a directory named by a random token, readable only by the service
  user, and is deleted 60 seconds after it is served or 15 minutes after it is made.
- the page, the api and the file all travel over tls. hsts is on.
- the file is not encrypted on the server's disk while it waits, because the server has to
  read it to send it. someone with root on the box could watch a download while it is in
  flight or read that temporary file. that is the limit of every server-side downloader;
  the difference here is that nothing is kept and nothing is logged.
- problem reports are opt-in. they carry the note you type, the page, the state and the
  browser's user agent, and no address.

## how it fits together

```
browser              static host            api (one vps)
-------              -----------            -------------
GET /, assets/*      <-- files, nothing runs
POST / {url, mode}   ---------------------> yt-dlp fetches, ffmpeg merges
                     <--------------------- {status: "tunnel", url}
GET /tunnel/<token>  ---------------------> the file, range-capable
```

The page never talks to the source site. It asks the API for a job, the API returns one URL, and
the browser streams that URL to disk with `fetch` and a `ReadableStream`, so the progress bar is
real bytes rather than a spinner. The static half can be cached anywhere and costs nothing to
serve; every byte of media passes through the API, which is the part with a bandwidth bill.

The page adds what the API cannot: a queue with real byte progress and mid-transfer cancel, one to
five parallel downloads per tab, a picker grid when a post holds several files, service detection
as you type, and the cobalt v11 settings set mapped one-to-one onto request keys. `404.html` is
what makes `https://mdown.cc/<pasted link>` work on a static host: the host serves it for unknown
paths, and it hands the path back to the app.

`POST /` and `GET /tunnel/<token>` are the cobalt v11 shape, so an ordinary cobalt instance works
as the backend too. `/probe`, `/report`, `/health` and `/uptime` are mdown's own additions,
metadata before download, a bug report from the status page, and the numbers that page shows.

The three local tools (`#remux`, `#subs`, `#clean`) run the other way: `assets/vendor/ffmpeg/`
is ffmpeg.wasm in the tab, the file goes into the WASM filesystem and comes back as a blob. No
request carries it. The engine is about 31 MB, so it is imported only when a tool is first used.

## tests

```sh
./tests/run-all.sh          # everything
./tests/run-all.sh backend  # python only
```

**147 backend tests** (`server/tests`: config, jobs, security, server, uptime, board) and **506 browser
assertions** across 23 suites (the picker suite runs twice, once at phone width), plus the
privacy check that fails the build if the published site carries a name, an email or a tracker.
The runner starts its own mock API on port 4320 and a static server on 4331, then drives headless
Chrome.

Requirements are `python3` and Google Chrome at `/Applications/Google Chrome.app/Contents/MacOS/Google Chrome`.
On another OS, point `CHROME` at your binary. The backend alone needs no network and no browser:

```sh
cd server && python3 -m unittest discover -s tests
```

Do not pass `--virtual-time-budget` to the browser suites: it freezes the clock the WASM engine
needs and they hang.

## licence

MIT, all of it except one directory. The full text is in [LICENSE](LICENSE).

`assets/vendor/ffmpeg/` is `@ffmpeg/core` 0.12.6 (about 31 MB), built from ffmpeg and released
under **GPL-3.0**. It is not MIT and the MIT licence above does not cover it. If you fork this and
republish, that directory keeps its own terms: ship its notices with it, keep the build
identifiable as `@ffmpeg/core` 0.12.6, and offer the corresponding source as GPL-3.0 requires.
The GPL covers the engine; everything in this repo outside `assets/vendor/` is MIT.

Protocol and behaviour follow [imputnet/cobalt](https://github.com/imputnet/cobalt) (v11 API).
This is an independent project and is not affiliated with it.
