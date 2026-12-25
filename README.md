# LocalTube

**A private YouTube for your home network.** Upload videos from your phone over Wi-Fi and watch them
on any device, without sending anything to the internet.

LocalTube is a single program (Go, with the website embedded) plus [FFmpeg](https://ffmpeg.org). It
keeps your original files untouched and makes a copy that plays in every browser, including HDR and
Dolby Vision videos from iPhones.

[Português](README.pt-BR.md)

![Home page, dark theme](docs/screenshots/home-dark.jpg)

| Video page | Upload |
|---|---|
| ![Video page](docs/screenshots/watch-dark.jpg) | ![Upload page](docs/screenshots/upload-light.jpg) |

![On a phone](docs/screenshots/phones.jpg)

## Features

- **A channel for each person**: everyone in the house signs in and uploads to their own channel, with a
  name, @handle, picture, banner and description. Videos from every channel appear together on the home
  page, and each channel has its own page. Only the channel owner (or an administrator) can edit or
  delete its videos.
- **Resumable uploads** from the browser ([tus](https://tus.io) protocol): if the Wi-Fi drops, the screen
  locks or the page reloads, the upload continues from the last byte, even from another device.
  Duplicates are detected, and an upload can be cancelled.
- **iPhone Shortcut**: send videos straight from the Photos share sheet, as the original HEVC/HDR file,
  without keeping Safari open. Each channel has its own key, so videos land in the right channel. The
  app shows a step-by-step guide.
- **Automatic conversion** to MP4 H.264 (up to 1080p) that plays anywhere. HDR (HLG, Dolby Vision,
  HDR10) is tone-mapped to SDR with natural colors. Videos that are already compatible are only remuxed.
  The recording date, rotation and audio are kept.
- **Intel Quick Sync**: when an Intel GPU is available, conversion runs on it (2 to 3 times faster for
  SDR video, much less CPU), with an automatic fallback to the CPU.
- **YouTube-like interface**: grid with filters by year and HDR, search, video page with "up next",
  likes (one per account, no dislike), comments (which can be liked too), playback that resumes where you stopped, light and dark themes,
  phone layout, installable as an app.
- **Live broadcasts** from the phone's camera, straight from Safari, with no app: everyone on the network
  watches about 4 seconds behind and comments. When the live ends, it becomes a video at the same link.
- **Watch the original** in full quality on devices that play HEVC (iPhone, Mac), or download it.
- **Trash**: deleted videos can be restored; only "Delete forever" removes the files.
- **English and Portuguese**, chosen from the browser or fixed in the settings.
- **Private by default**: answers only on your local network; you choose who can create channels and
  whether visitors must sign in to watch; optional site-wide password.
- **One binary**, no database server: SQLite, no CGO. Runs on Windows, Linux and macOS, or in Docker.

## Getting started

### Requirements

- **FFmpeg** with `ffprobe`, `libx264` and `zscale` (for HDR). The common builds have them:
  `winget install Gyan.FFmpeg` on Windows, `brew install ffmpeg` on macOS, `apt install ffmpeg` on
  Debian/Ubuntu. If it is not in the PATH, set `LOCALTUBE_FFMPEG` and `LOCALTUBE_FFPROBE`.

### Run the binary

Download a binary from the [releases](https://github.com/gabrielsouto/localtube/releases) or build it
(Go 1.26 or newer):

```sh
go install github.com/gabrielsouto/localtube@latest
localtube
```

Open http://localhost:8090. On your phone, connected to the same Wi-Fi, use the address shown in the
side menu under "Open on your phone" (for example `https://localtube.local:8443/`). See
[A fixed address](#a-fixed-address) to drop the port too.

On Windows, allow LocalTube through the firewall when asked, otherwise phones can't reach it.

Everything is stored in `./data`: the database `localtube.db`, the videos in `media/` (originals,
browser copies and thumbnails) and logs in `logs/`.

### Docker

```sh
docker compose up -d --build
```

See [docker-compose.yml](docker-compose.yml). A container can't see the computer's network address,
so set `LOCALTUBE_PUBLIC_URL` (for example `http://192.168.0.10:8090`) to show the right address for
phones. On Linux, create the `data` folder before starting (`mkdir data`) so it belongs to your user
(the container runs as uid 1000). Quick Sync is not used inside the container.

## Configuration

Every setting can come from (later wins) its default, a config file, an environment variable and,
for the common ones, a command-line flag (`localtube serve -h`).

The config file is `localtube.conf` in the current folder or in the data folder (or `-config <file>`),
with `name = value` lines. `localtube config` prints a complete example with every setting, also in
[localtube.example.conf](localtube.example.conf).

| Setting | Environment variable | Default | Description |
|---|---|---|---|
| `addr` | `LOCALTUBE_ADDR` | `:8090` | listen address (host:port) |
| `https_addr` | `LOCALTUBE_HTTPS_ADDR` | `:8443` | second address, with HTTPS: phones only allow the camera (live broadcasts) on secure pages (off = disabled) |
| `local_name` | `LOCALTUBE_LOCAL_NAME` | `localtube` | name announced on the home network, so the address never changes: localtube = localtube.local (off = disabled) |
| `http_redirect` | `LOCALTUBE_HTTP_REDIRECT` | `false` | also answer on port 80 of the home network addresses, leading to the HTTPS address |
| `data` | `LOCALTUBE_DATA` | `data` | data folder: database, logs, cache and, by default, videos |
| `media` | `LOCALTUBE_MEDIA` | | videos folder (default `<data>/media`) |
| `base_path` | `LOCALTUBE_BASE_PATH` | `/` | URL prefix when served behind a reverse proxy, e.g. /localtube/ |
| `name` | `LOCALTUBE_NAME` | `LocalTube` | site name |
| `lang` | `LOCALTUBE_LANG` | `auto` | interface language: auto (from the browser), en or pt-BR |
| `tz` | `LOCALTUBE_TZ` | | time zone for dates, e.g. America/New_York (default: system or TZ) |
| `ffmpeg` | `LOCALTUBE_FFMPEG` | `ffmpeg` | FFmpeg executable (name in PATH or full path) |
| `ffprobe` | `LOCALTUBE_FFPROBE` | `ffprobe` | FFprobe executable (name in PATH or full path) |
| `encoder` | `LOCALTUBE_ENCODER` | `auto` | auto (Intel Quick Sync when available), qsv or libx264 (CPU only) |
| `max_short_side` | `LOCALTUBE_MAX_SHORT_SIDE` | `1080` | shorter side of the browser copy, in pixels |
| `max_fps` | `LOCALTUBE_MAX_FPS` | `60` | maximum frame rate of the browser copy |
| `crf` | `LOCALTUBE_CRF` | `22` | libx264 quality (lower = better and bigger) |
| `qsv_quality` | `LOCALTUBE_QSV_QUALITY` | `0` | Quick Sync quality (global_quality); 0 = crf + 3 |
| `x264_preset` | `LOCALTUBE_X264_PRESET` | `veryfast` | libx264 preset (ultrafast ... veryslow) |
| `audio_bitrate` | `LOCALTUBE_AUDIO_BITRATE` | `160k` | AAC audio bitrate of the browser copy |
| `chunk_mb` | `LOCALTUBE_CHUNK_MB` | `8` | browser upload part size, in MB |
| `max_upload_gb` | `LOCALTUBE_MAX_UPLOAD_GB` | `0` | largest accepted video, in GB (0 = no limit) |
| `reserve_gb` | `LOCALTUBE_RESERVE_GB` | `5` | disk space that must remain free, in GB |
| `stale_upload_days` | `LOCALTUBE_STALE_UPLOAD_DAYS` | `7` | unfinished uploads are deleted after this many days |
| `page_size` | `LOCALTUBE_PAGE_SIZE` | `48` | videos per page on the home page |
| `shortcut` | `LOCALTUBE_SHORTCUT` | `true` | enable the iOS Shortcut upload endpoint |
| `shortcut_key` | `LOCALTUBE_SHORTCUT_KEY` | | shared iOS Shortcut key from before channels (each channel has its own key; videos sent with this one go to the first administrator) |
| `lan_only` | `LOCALTUBE_LAN_ONLY` | `true` | answer only to local network host names (localhost, private IPs, .local) |
| `allowed_hosts` | `LOCALTUBE_ALLOWED_HOSTS` | | extra host names to accept, comma separated |
| `public_url` | `LOCALTUBE_PUBLIC_URL` | | address shown for phones, e.g. http://192.168.0.10:8090 (default: detected) |
| `username` | `LOCALTUBE_USERNAME` | | HTTP Basic auth user (default localtube when a password is set) |
| `password` | `LOCALTUBE_PASSWORD` | | HTTP Basic auth password; empty = no login |
| `signup` | `LOCALTUBE_SIGNUP` | `open` | who creates channels: open (anyone on the network) or admin (only administrators) |
| `guest_access` | `LOCALTUBE_GUEST_ACCESS` | `true` | visitors who are not signed in can watch (false = sign in to watch) |
| `dev` | `LOCALTUBE_DEV` | `false` | development: read templates and static files from ./web |

## Channels and accounts

Every account is a channel. Watching needs no account (unless `guest_access = false`), but uploading
does: the **Upload** button asks visitors to sign in with their @handle and password.

- **The first channel** is created on the first visit to the sign-up page (`/signup`, or any page that
  needs an account). It becomes the **administrator** and receives every video that was already in the
  library, so upgrading from a version without channels keeps your videos.
- **More channels**: with `signup = open` (the default) anyone on the network can create a channel at
  `/signup`. With `signup = admin`, only administrators create them, on the **Accounts** page, and hand
  out the password.
- **Permissions**: people edit, delete and restore only their own channel's videos, and see only their
  own trash and conversion queue. Administrators can do everything, set a new password for someone who
  forgot theirs and make other channels administrators.
- **Customize channel** (`/settings`): name, @handle, description, picture and banner (any photo; it is
  cropped and converted to JPEG with FFmpeg) and the password. Changing the password signs out the other
  devices.
- Sessions last a year and are kept in the database (only a hash of the cookie). Passwords are stored as
  PBKDF2-SHA256 hashes.

## How it works

1. **Upload.** The browser sends the video in parts with the tus protocol. Before each file, LocalTube
   checks whether it is already in the library (same name and size) and whether an unfinished upload
   of it exists, to continue it. A watchdog restarts parts that stall (iOS Safari can leave a
   connection hanging after going to the background).
2. **Original kept.** The file arrives untouched in `media/originals/`.
3. **Conversion.** A worker inside the program converts one video at a time to `media/web/` and makes a
   thumbnail in `media/thumbs/`. FFmpeg runs with low priority so the computer stays responsive.
   - H.264 SDR video up to 1080p is only remuxed, without losing quality.
   - HDR (HLG, Dolby Vision, PQ) is converted to SDR BT.709 with the Mobius tone mapping curve, which
     keeps skin and sky tones close to the original.
   - With Quick Sync, SDR video is decoded, scaled and encoded on the GPU. HDR is decoded and scaled on
     the GPU, and its colors go through a 3D LUT that FFmpeg generates from the CPU path, so the image is
     the same. If the GPU fails with a video, it is converted again on the CPU.
4. **Watch.** The video page plays the H.264 copy with seeking (HTTP Range). Cards and the video page
   update by themselves while a video converts.

Measured on an Intel Core i7 (Ice Lake, Iris Plus), 11.5 s of video:

| Video | CPU only | Quick Sync |
|---|---|---|
| 4K60 HDR HLG (like an iPhone video) | 19.7 s · 137 s of CPU | 11 s · 40 s of CPU, same image |
| 4K30 HEVC SDR, vertical | 8.5 s · 52 s of CPU | 2.7 s · 2 s of CPU |
| 4K30 H.264 SDR | 5.6 s · 37 s of CPU | 2.7 s · 2 s of CPU |

## iPhone Shortcut

Safari pauses uploads when it leaves the screen. To send videos straight from Photos, with the
original file, build the Shortcut described on the **iPhone Shortcut** page of LocalTube (`/shortcut`).

It makes a `PUT /api/shortcut` request with the whole video as the body and the headers
`X-LocalTube-Key` (shown on that page) and, optionally, `X-Filename`. The answer is short text for a
notification. Set `LOCALTUBE_SHORTCUT=false` to turn it off.

The key belongs to a channel: each person sees their own on the Shortcut page and can replace it there
(**New key**). Shortcuts built before channels existed keep working with the old shared key; their
videos go to the first administrator's channel.

## A fixed address

LocalTube announces the name `localtube.local` on the home network (mDNS), and it follows the computer when
its IP changes. iPhones, iPads, Macs and Windows understand it with no setup. To open it without a port, at
`https://localtube.local/`, set `https_addr = :443`, if no other program uses port 443. With
`http_redirect = true`, typing just `localtube.local` works too: port 80 leads to the HTTPS address. On
Linux, ports below 1024 need extra permission.

The one-word name, `https://localtube/`, is already in the certificate, but the network's DNS has to find
it: add a `localtube` record for the computer's (reserved) IP on your router. For a single computer, a line
in its hosts file is enough.

In Docker the announcement doesn't reach the home network, so use the computer's IP.

## Live broadcasts

On the phone, tap **+** and **Go live**, give it a title, open the camera and tap the red button. The live
appears first on the home page with a LIVE badge. You can switch cameras, mute the microphone, turn the
phone, and read the comments over the picture. When you end it, the recording joins your channel, with
the same link, likes and comments.

- **HTTPS.** Phones only allow the camera on secure pages, so LocalTube also answers on
  `https://localtube.local:8443` (`https_addr`), with a certificate made by your own computer. Safari shows a
  warning the first time (**Show Details › visit this website**); the live page also explains how to
  install the certificate, so the warning never appears. The local authority is in `data/tls/` and can
  only sign for home network addresses. Allow port 8443 in the computer's firewall.
- **Keep Safari on the screen.** iPhones stop the camera when Safari goes to the background or the screen
  locks (LocalTube keeps the screen on). Come back and the live continues; after 2 minutes without news
  from the phone it ends by itself and the recording is saved.
- **Wi-Fi drops** don't lose anything while the page stays open: the phone keeps recording and sends what
  is missing when the connection is back.
- **Encoding** runs on Intel Quick Sync (up to 1080p) or on the CPU (720p). The saved recording keeps the
  quality the phone sent.

## Commands

```sh
localtube                            # start (same as "localtube serve")
localtube serve -addr :9000 -lang pt-BR
localtube import ~/Videos/Trip       # import a folder (copies; -move moves the files)
localtube import -channel @ana ~/Videos/Ana   # into a channel (default: the first administrator)
localtube config > localtube.conf    # a config file with every setting
localtube version
```

Imported videos are converted while LocalTube is running. The log is in `data/logs/localtube.log`; the
FFmpeg log of a failed conversion is in `data/logs/ffmpeg-<id>.log`.

## Security

LocalTube is meant for a home network. By default it only answers to local network host names
(localhost, private IP addresses, `.local` names) and refuses form posts from other sites. Anyone on
your Wi-Fi who knows the address can watch; uploading, editing and deleting need a signed-in channel,
and with `signup = open` anyone on the network can create one. For more control, set `signup = admin`
(only administrators create channels) and `guest_access = false` (sign in to watch). Set
`LOCALTUBE_PASSWORD` to also put the whole site behind a shared password (HTTP Basic auth; the iOS
Shortcut keeps using its own key). To expose it on the internet, put it behind a reverse proxy with
HTTPS, set `LOCALTUBE_ALLOWED_HOSTS`, `signup = admin` and `guest_access = false`.

## Development

```sh
go run . -dev                # serves templates and static files from ./web (edit and reload)
go test ./...

npm install
npm run build                # Tailwind CSS + copies Alpine, HTMX, Plyr, tus-js-client and icons to web/
npm run watch:css            # rebuild the CSS on save
```

The generated files (`web/static/css/app.css`, `web/static/vendor/`, `web/icons/`) are committed, so
building the binary does not need Node.

```
main.go               commands (serve, import, config)
internal/config       settings: defaults, config file, environment, flags
internal/i18n         translations (English, Portuguese) and date/number formatting
internal/store        SQLite database (items, uploads, settings)
internal/media        folders, FFmpeg (probe, conversion plan, progress, thumbnails), Quick Sync
internal/worker       conversion queue
internal/live         live broadcasts: receives the phone's recording, HLS while it is on, final video
internal/localtls     local certificate authority for the HTTPS address
internal/server       pages, API, tus uploads, iOS Shortcut, files with Range
web/                  templates, CSS/JS, icons (embedded in the binary)
```

Built with Go's standard library (`net/http`), [modernc.org/sqlite](https://modernc.org/sqlite),
[tusd](https://github.com/tus/tusd), [HTMX](https://htmx.org), [Alpine.js](https://alpinejs.dev),
[Tailwind CSS](https://tailwindcss.com), [Plyr](https://plyr.io), [hls.js](https://github.com/video-dev/hls.js), [tus-js-client](https://github.com/tus/tus-js-client)
and [Lucide](https://lucide.dev) icons. The demo videos in the screenshots are generated by FFmpeg.

To add a language, copy `internal/i18n/pt.go`, translate it, register it in `internal/i18n/i18n.go`
and add the browser strings to `web/static/js/app.js`. `go test ./internal/i18n` lists anything missing.

## License

[MIT](LICENSE)
